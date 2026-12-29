package computervision

import (
	"image"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	geo "github.com/kellydunn/golang-geo"
	"github.com/kerberos-io/agent/machinery/src/capture"
	"github.com/kerberos-io/agent/machinery/src/conditions"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/motion"
	"github.com/kerberos-io/agent/machinery/src/packets"
	log "github.com/sirupsen/logrus"
)

// buildRegionPolygon converts a motion region's coordinates into a polygon in
// frame space, scaling them by the given ratios. Every vertex is kept: the
// polygon's even-odd Contains test handles concave shapes, so a vertex that
// falls inside the shape built so far is part of the outline, not a duplicate.
func buildRegionPolygon(coordinates []models.Coordinate, widthRatio, heightRatio float64) geo.Polygon {
	poly := geo.Polygon{}
	for _, c := range coordinates {
		poly.Add(geo.NewPoint(c.X*widthRatio, c.Y*heightRatio))
	}
	return poly
}

// regionScale returns the factors that map a motion region's coordinates to
// pixels of a cols x rows frame. A normalized region (0-1) is multiplied by the
// frame size. A legacy region is in pixels of the base frame the editors drew
// on, so it is scaled by frame size ÷ base size; without a known base size (or
// frame) its coordinates are used as frame pixels.
func regionScale(region *models.Region, cols, rows, baseWidth, baseHeight int) (float64, float64) {
	if region.IsNormalized() {
		return float64(cols), float64(rows)
	}
	if baseWidth > 0 && baseHeight > 0 && cols > 0 && rows > 0 {
		return float64(cols) / float64(baseWidth), float64(rows) / float64(baseHeight)
	}
	return 1.0, 1.0
}

// buildMotionRegions converts the motion region into one polygon per region
// in frame space (for the mask), and the same polygons as integer image pixels
// (for the motion event's live-view overlay).
func buildMotionRegions(region *models.Region, cols, rows, baseWidth, baseHeight int) ([]geo.Polygon, [][]map[string]int) {
	if region == nil {
		return nil, nil
	}
	widthRatio, heightRatio := regionScale(region, cols, rows, baseWidth, baseHeight)
	var polyObjects []geo.Polygon
	var regionPolygons [][]map[string]int
	for _, polygon := range region.Polygon {
		polyObjects = append(polyObjects, buildRegionPolygon(polygon.Coordinates, widthRatio, heightRatio))
		var pts []map[string]int
		for _, c := range polygon.Coordinates {
			pts = append(pts, map[string]int{
				"x": int(c.X * widthRatio),
				"y": int(c.Y * heightRatio),
			})
		}
		if len(pts) > 0 {
			regionPolygons = append(regionPolygons, pts)
		}
	}
	return polyObjects, regionPolygons
}

// pixelSpan is a run of adjacent pixels on one row: the pixel indexes
// (y*cols+x) from start up to, but not including, end.
type pixelSpan struct {
	start, end int
}

// buildRegionMask lists, per region, the pixels of a cols x rows frame that
// fall inside that region, in frame order, and returns how many there are. The
// pixels are kept as spans: a list of every index takes 16 MB for a region that
// covers a 1080p frame. Motion is evaluated
// independently per region: pixels are NOT shared between regions, so the
// threshold must be exceeded within a single region to trigger.
func buildRegionMask(polyObjects []geo.Polygon, cols, rows int) ([][]pixelSpan, int) {
	spansPerRegion := make([][]pixelSpan, len(polyObjects))
	total := 0
	for y := 0; y < rows; y++ {
		for x := 0; x < cols; x++ {
			point := geo.NewPoint(float64(x), float64(y))
			for idx, poly := range polyObjects {
				if poly.Contains(point) {
					pixel := y*cols + x
					total++
					spans := spansPerRegion[idx]
					if x > 0 && len(spans) > 0 && spans[len(spans)-1].end == pixel {
						spans[len(spans)-1].end++
					} else {
						spansPerRegion[idx] = append(spans, pixelSpan{start: pixel, end: pixel + 1})
					}
				}
			}
		}
	}
	return spansPerRegion, total
}

func ProcessMotion(motionCursor *packets.QueueCursor, configuration *models.Configuration, communication *models.Communication, mqttClient mqtt.Client, rtspClient capture.RTSPClient) {

	log.Debug("computervision.main.ProcessMotion(): start motion detection")
	config := configuration.Config
	loc, _ := time.LoadLocation(config.Timezone)

	var isPixelChangeThresholdReached = false
	var changesToReturn = 0
	var motionRectangle models.MotionRectangle
	var motionRectangles []models.MotionRectangle

	// Motion mode detects (unless capture.motion is "false") and triggers
	// recordings. Continuous mode records 24/7, so it only detects when a
	// region is drawn (and the sensitivity isn't explicitly 0), and only
	// publishes motion events: it never triggers a recording, and the
	// recorder doesn't read HandleMotion in continuous mode.
	plan := motion.PlanFor(config)
	pixelThreshold := plan.Threshold

	if !plan.Detect {

		if plan.Continuous {
			log.Info("computervision.main.ProcessMotion(): continuous recording enabled without a motion region (or with motion sensitivity 0), so no motion detection required.")
		} else {
			log.Info("computervision.main.ProcessMotion(): motion detection is disabled.")
		}

	} else {

		if plan.Continuous {
			log.Info("computervision.main.ProcessMotion(): continuous recording enabled with a motion region, publishing motion events without triggering recordings.")
		} else {
			log.Info("computervision.main.ProcessMotion(): motion detected is enabled, so starting the motion detection.")
		}

		// Initialise first 2 elements
		var imageArray [3]*image.Gray

		j := 0

		var cursorError error
		var pkt packets.Packet

		for cursorError == nil {
			pkt, cursorError = motionCursor.ReadPacket()
			// Check If valid package.
			if len(pkt.Data) > 0 && pkt.IsKeyFrame {
				grayImage, err := rtspClient.DecodePacketRaw(pkt)
				if err == nil {
					imageArray[j] = &grayImage
					j++
				}
			}
			if j == 3 {
				break
			}
		}

		// Frame dimensions + the motion region polygon(s) in image space, shipped
		// with each motion event so the live view can draw a motion-debug overlay
		// (the boxes below + the detection region).
		var imageCols, imageRows int
		img := imageArray[0]
		if img != nil {
			bounds := img.Bounds()
			imageRows = bounds.Dy()
			imageCols = bounds.Dx()
		}

		// Scale the region to the decoded frame: normalized coordinates by the
		// frame size, legacy (base-frame pixel) coordinates by frame ÷ base size.
		polyObjects, regionPolygons := buildMotionRegions(config.Region, imageCols, imageRows,
			config.Capture.IPCamera.BaseWidth, config.Capture.IPCamera.BaseHeight)

		var spansPerRegion [][]pixelSpan
		totalCoordinates := 0
		if img != nil {
			spansPerRegion, totalCoordinates = buildRegionMask(polyObjects, imageCols, imageRows)
		}

		// If no region is set, we'll skip the motion detection
		if totalCoordinates > 0 {

			for cursorError == nil {
				pkt, cursorError = motionCursor.ReadPacket()

				// Check If valid package.
				if len(pkt.Data) == 0 || !pkt.IsKeyFrame {
					continue
				}

				grayImage, err := rtspClient.DecodePacketRaw(pkt)
				if err == nil {
					imageArray[2] = &grayImage
				}

				// We might have different conditions enabled such as time window or uri response.
				// We'll validate those conditions and if not valid we'll not do anything.
				detectMotion, err := conditions.Validate(loc, configuration)
				if !detectMotion && err != nil {
					log.Debug("computervision.main.ProcessMotion(): " + err.Error() + ".")
				}

				if detectMotion {

					// Remember additional information about the result of findmotion
					isPixelChangeThresholdReached, changesToReturn, motionRectangle, motionRectangles = FindMotion(imageArray, spansPerRegion, pixelThreshold)
					if isPixelChangeThresholdReached {

						motion.Publish(mqttClient, configuration, motion.Event{
							Source:  motion.SourcePixel,
							Changes: changesToReturn,
							Overlay: map[string]interface{}{
								// Live-view motion-debug overlay data. The boxes/region
								// are in the MOTION frame's pixel space (width/height =
								// the stream motion ran on, i.e. the sub stream when
								// set). mainWidth/mainHeight are the MAIN stream's
								// dimensions so the live view can extrapolate the
								// boxes/region onto the high-res main view it shows —
								// we know both, so no guessing from the <video> element.
								"width":      imageCols,
								"height":     imageRows,
								"mainWidth":  configuration.Config.Capture.IPCamera.Width,
								"mainHeight": configuration.Config.Capture.IPCamera.Height,
								"regions":    motionRectangles,
								"polygon":    regionPolygons,
								// Motion sensitivity = the pixel-change threshold that must
								// be exceeded before motion triggers. The live view renders
								// a reference square of sqrt(threshold) px (in this MOTION
								// frame's pixel space) so the user can visually gauge how
								// large a moving object must be before it is detected.
								"pixelChangeThreshold": pixelThreshold,
							},
						})

						// Trigger motion-based recording — never in continuous mode
						// (plan.TriggerRecording is false there).
						if plan.TriggerRecording {
							dataToPass := models.MotionDataPartial{
								Timestamp:       time.Now().Unix(),
								NumberOfChanges: changesToReturn,
								Rectangle:       motionRectangle,
							}
							if !communication.TrySendMotion(dataToPass) {
								log.Warn("computervision.main.ProcessMotion(): motion channel unavailable or full, dropping recording trigger")
							}
						}
					}
				}

				imageArray[0] = imageArray[1]
				imageArray[1] = imageArray[2]
			}

			if img != nil {
				img = nil
			}
		}
	}

	log.Debug("computervision.main.ProcessMotion(): stop the motion detection.")
}

func FindMotion(imageArray [3]*image.Gray, spansPerRegion [][]pixelSpan, pixelChangeThreshold int) (thresholdReached bool, changesDetected int, motionRectangle models.MotionRectangle, motionRectangles []models.MotionRectangle) {
	image1 := imageArray[0]
	image2 := imageArray[1]
	image3 := imageArray[2]
	threshold := 60

	// Evaluate each region INDEPENDENTLY — pixels are not shared between regions,
	// so the threshold must be exceeded within a single region to trigger. The
	// overall rectangle (recording metadata) and the per-cluster rectangles
	// (live-view overlay) are aggregated across all regions.
	var combinedRectangles []models.MotionRectangle
	var overall models.MotionRectangle
	haveOverall := false
	totalChanges := 0
	for _, spansToCheck := range spansPerRegion {
		if len(spansToCheck) == 0 {
			continue
		}
		changes, rect, rects := AbsDiffBitwiseAndThreshold(image1, image2, image3, threshold, spansToCheck)
		totalChanges += changes
		if changes > pixelChangeThreshold {
			thresholdReached = true
		}
		combinedRectangles = append(combinedRectangles, rects...)
		if changes > 0 {
			if !haveOverall {
				overall = rect
				haveOverall = true
			} else {
				overall = unionMotionRectangle(overall, rect)
			}
		}
	}

	return thresholdReached, totalChanges, overall, combinedRectangles
}

// unionMotionRectangle returns the smallest rectangle that contains both a and b.
func unionMotionRectangle(a, b models.MotionRectangle) models.MotionRectangle {
	minX := a.X
	if b.X < minX {
		minX = b.X
	}
	minY := a.Y
	if b.Y < minY {
		minY = b.Y
	}
	maxX := a.X + a.Width
	if b.X+b.Width > maxX {
		maxX = b.X + b.Width
	}
	maxY := a.Y + a.Height
	if b.Y+b.Height > maxY {
		maxY = b.Y + b.Height
	}
	return models.MotionRectangle{
		X:      minX,
		Y:      minY,
		Width:  maxX - minX,
		Height: maxY - minY,
	}
}

func AbsDiffBitwiseAndThreshold(img1 *image.Gray, img2 *image.Gray, img3 *image.Gray, threshold int, spansToCheck []pixelSpan) (int, models.MotionRectangle, []models.MotionRectangle) {
	changes := 0
	cols := img1.Bounds().Dx()
	rows := img1.Bounds().Dy()
	var pixelList [][]int
	for _, span := range spansToCheck {
		for pixel := span.start; pixel < span.end; pixel++ {
			diff := int(img3.Pix[pixel]) - int(img1.Pix[pixel])
			diff2 := int(img3.Pix[pixel]) - int(img2.Pix[pixel])
			if (diff > threshold || diff < -threshold) && (diff2 > threshold || diff2 < -threshold) {
				changes++
				// Store the pixel coordinates where the change is detected
				pixelList = append(pixelList, []int{pixel % cols, pixel / cols})
			}
		}
	}

	// Calculate rectangle of pixelList (startX, startY, endX, endY)
	var motionRectangle models.MotionRectangle
	if len(pixelList) > 0 {
		startX := pixelList[0][0]
		startY := pixelList[0][1]
		endX := startX
		endY := startY
		for _, pixel := range pixelList {
			if pixel[0] < startX {
				startX = pixel[0]
			}
			if pixel[1] < startY {
				startY = pixel[1]
			}
			if pixel[0] > endX {
				endX = pixel[0]
			}
			if pixel[1] > endY {
				endY = pixel[1]
			}
		}
		log.WithFields(log.Fields{
			"component": "computer_vision",
			"end_x":     endX,
			"end_y":     endY,
			"event":     "motion_bounds_detected",
			"start_x":   startX,
			"start_y":   startY,
		}).Debug("Motion bounds detected")
		motionRectangle = models.MotionRectangle{
			X:      startX,
			Y:      startY,
			Width:  endX - startX,
			Height: endY - startY,
		}
		log.WithFields(log.Fields{
			"component": "computer_vision",
			"event":     "motion_rectangle_created",
			"height":    motionRectangle.Height,
			"width":     motionRectangle.Width,
			"x":         motionRectangle.X,
			"y":         motionRectangle.Y,
		}).Debug("Motion rectangle created")
	}

	// Cluster the changed pixels into separate bounding boxes so the live view can
	// visualise WHERE motion happened (a single overall rectangle is useless when
	// two objects move in opposite corners). Cheap grid-based connected components.
	motionRectangles := clusterMotionRectangles(pixelList, cols, rows)

	return changes, motionRectangle, motionRectangles
}

// clusterMotionRectangles groups the changed-pixel coordinates into a handful of
// bounding boxes using connected-components on a coarse grid (8-connectivity).
// It is intentionally lightweight — it runs only when the motion threshold is
// reached and the boxes are meant for a debug overlay, not precise detection.
func clusterMotionRectangles(pixelList [][]int, cols, rows int) []models.MotionRectangle {
	if len(pixelList) == 0 || cols <= 0 || rows <= 0 {
		return nil
	}

	// ~40 cells across the longest side keeps the grid small (cheap to cluster)
	// while still separating distinct motion blobs.
	const gridDim = 40
	cellW := cols / gridDim
	if cellW < 1 {
		cellW = 1
	}
	cellH := rows / gridDim
	if cellH < 1 {
		cellH = 1
	}
	gCols := (cols + cellW - 1) / cellW
	gRows := (rows + cellH - 1) / cellH

	grid := make([]bool, gCols*gRows)
	for _, p := range pixelList {
		cx := p[0] / cellW
		cy := p[1] / cellH
		if cx >= 0 && cx < gCols && cy >= 0 && cy < gRows {
			grid[cy*gCols+cx] = true
		}
	}

	visited := make([]bool, gCols*gRows)
	var rectangles []models.MotionRectangle
	const maxBoxes = 12
	stack := make([][2]int, 0, 64)

	for cy := 0; cy < gRows; cy++ {
		for cx := 0; cx < gCols; cx++ {
			idx := cy*gCols + cx
			if !grid[idx] || visited[idx] {
				continue
			}

			// Flood-fill this component (8-connectivity) and track its extent.
			minX, minY, maxX, maxY := cx, cy, cx, cy
			cellCount := 0
			stack = stack[:0]
			stack = append(stack, [2]int{cx, cy})
			visited[idx] = true
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				ccx, ccy := cur[0], cur[1]
				cellCount++
				if ccx < minX {
					minX = ccx
				}
				if ccy < minY {
					minY = ccy
				}
				if ccx > maxX {
					maxX = ccx
				}
				if ccy > maxY {
					maxY = ccy
				}
				for dy := -1; dy <= 1; dy++ {
					for dx := -1; dx <= 1; dx++ {
						nx, ny := ccx+dx, ccy+dy
						if nx < 0 || ny < 0 || nx >= gCols || ny >= gRows {
							continue
						}
						nIdx := ny*gCols + nx
						if grid[nIdx] && !visited[nIdx] {
							visited[nIdx] = true
							stack = append(stack, [2]int{nx, ny})
						}
					}
				}
			}

			// Skip single-cell specks (sensor noise) unless it's the only motion.
			if cellCount < 2 && len(pixelList) > 4 {
				continue
			}

			x := minX * cellW
			y := minY * cellH
			w := (maxX - minX + 1) * cellW
			h := (maxY - minY + 1) * cellH
			if x+w > cols {
				w = cols - x
			}
			if y+h > rows {
				h = rows - y
			}
			rectangles = append(rectangles, models.MotionRectangle{X: x, Y: y, Width: w, Height: h})
			if len(rectangles) >= maxBoxes {
				return rectangles
			}
		}
	}

	return rectangles
}
