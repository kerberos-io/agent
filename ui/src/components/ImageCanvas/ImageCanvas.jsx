import React from 'react';
import PropTypes from 'prop-types';
import { CanvasTools } from 'vott-ct';
import { SelectionMode } from 'vott-ct/lib/js/CanvasTools/Interface/ISelectorSettings';
import { RegionDataType } from 'vott-ct/lib/js/CanvasTools/Core/RegionData';
import './ImageCanvas.css';

// A region's coordinate_space. "normalized": every polygon coordinate is a
// fraction (0-1) of the frame width/height. Anything else (missing, empty,
// "pixels") is legacy: pixels of the agent's base frame, which is the size of
// the snapshot this editor draws on. Only the field decides, never the values.
export const COORDINATE_SPACE_NORMALIZED = 'normalized';

export const isNormalizedCoordinateSpace = (coordinateSpace) =>
  coordinateSpace === COORDINATE_SPACE_NORMALIZED;

// Normalized values are stored clamped to [0, 1] and rounded to 4 decimals.
export const roundNormalized = (value) => {
  if (!Number.isFinite(value) || value <= 0) return 0;
  if (value >= 1) return 1;
  return Math.round(value * 10000) / 10000;
};

// Stored polygon coordinates -> pixels of the snapshot (w x h), the space the
// drawing code (scaleRegionToFrameSize) expects. Legacy coordinates already
// are those pixels.
export const toSourcePixels = (coordinates, coordinateSpace, w, h) => {
  if (!coordinates || !isNormalizedCoordinateSpace(coordinateSpace)) {
    return coordinates;
  }
  return coordinates.map((c) => ({ x: c.x * w, y: c.y * h }));
};

// A region in snapshot pixels (from scaleRegionToSourceSize) -> the stored
// coordinate space, so the config is saved in the format it was loaded in.
export const fromSourcePixels = (regionData, coordinateSpace, w, h) => {
  if (!regionData || !isNormalizedCoordinateSpace(coordinateSpace)) {
    return regionData;
  }
  if (!w || !h) {
    return regionData;
  }
  return {
    x: roundNormalized(regionData.x / w),
    y: roundNormalized(regionData.y / h),
    width: roundNormalized(regionData.width / w),
    height: roundNormalized(regionData.height / h),
    type: regionData.type,
    points: (regionData.points || []).map((p) => ({
      x: roundNormalized(p.x / w),
      y: roundNormalized(p.y / h),
    })),
  };
};

export class ImageCanvas extends React.Component {
  componentDidMount() {
    this.isUnmounted = false;
    this.width = 0;
    this.height = 0;

    this.loadImage = this.loadImage.bind(this);
    this.generateRandomTagsDescriptor =
      this.generateRandomTagsDescriptor.bind(this);
    this.tranformPolygon = this.tranformPolygon.bind(this);

    this.editorContainer = document.getElementById('editorDiv');
    this.toolbarContainer = document.getElementById('toolbarDiv');
    this.editor = new CanvasTools.Editor(this.editorContainer);
    const toolset = [
      {
        type: 0,
        action: 'none-select',
        iconFile: 'none-selection.svg',
        tooltip: 'Regions Manipulation (M)',
        key: ['M'],
        actionCallback: (action, rm, sl) => {
          sl.setSelectionMode({ mode: SelectionMode.NONE });
        },
        activate: false,
      },
      {
        type: 0,
        action: 'rect-select',
        iconFile: 'rect-selection.svg',
        tooltip: 'Rectangular box (R)',
        key: ['R'],
        actionCallback: (action, rm, sl) => {
          sl.setSelectionMode({ mode: SelectionMode.RECT });
        },
        activate: true,
      },
      {
        type: 0,
        action: 'polygon-select',
        iconFile: 'polygon-selection.svg',
        key: ['O', ' '],
        tooltip: 'Polygon-selection (O)',
        actionCallback: (action, rm, sl) => {
          sl.setSelectionMode({ mode: SelectionMode.POLYGON });
        },
        activate: false,
      },
    ];

    this.editor.addToolbar(this.toolbarContainer, toolset, '/assets/icons/');

    const { image } = this.props;
    this.loadImage(image, (img) => {
      if (this.isUnmounted || !this.editor) {
        return;
      }

      this.currentImage = img;
      if (this.width !== img.width || this.height !== img.height) {
        this.width = img.width;
        this.height = img.height;
        this.loadData(img);
      } else {
        this.editor.addContentSource(img);
      }
    });
  }

  componentDidUpdate(prevProps) {
    const imageChanged = prevProps.image !== this.props.image;
    const editorDataChanged = this.hasEditorDataChanged(prevProps);

    if (!imageChanged && !editorDataChanged) {
      return;
    }

    if (!imageChanged && editorDataChanged && this.currentImage) {
      this.loadData(this.currentImage);
      return;
    }

    const { image } = this.props;
    this.loadImage(image, (img) => {
      if (this.isUnmounted || !this.editor) {
        return;
      }

      this.currentImage = img;
      if (this.width !== img.width || this.height !== img.height) {
        this.width = img.width;
        this.height = img.height;
        this.loadData(img);
      } else if (editorDataChanged) {
        this.loadData(img);
      } else {
        this.editor.addContentSource(img);
      }
    });
  }

  componentWillUnmount() {
    this.isUnmounted = true;

    if (this.pendingImage) {
      this.pendingImage.onload = null;
      this.pendingImage.src = '';
      this.pendingImage = null;
    }

    this.currentImage = null;

    if (this.editor) {
      this.editor.onSelectionEnd = null;
      this.editor.onRegionMoveEnd = null;
      this.editor.onRegionDelete = null;

      if (this.editor.RM) {
        this.editor.RM.deleteAllRegions();
      }

      if (typeof this.editor.dispose === 'function') {
        this.editor.dispose();
      } else if (typeof this.editor.destroy === 'function') {
        this.editor.destroy();
      }

      this.editor = null;
    }

    if (this.toolbarContainer) {
      this.toolbarContainer.innerHTML = '';
      this.toolbarContainer = null;
    }

    if (this.editorContainer) {
      this.editorContainer.innerHTML = '';
      this.editorContainer = null;
    }
  }

  loadData = (image) => {
    if (!this.editor) {
      return;
    }

    const w = image.width;
    const h = image.height;

    this.editor.addContentSource(image).then(() => {
      if (this.isUnmounted || !this.editor) {
        return;
      }

      // Add exisiting polygons
      this.editor.RM.deleteAllRegions();
      const { polygons, coordinateSpace } = this.props;
      if (polygons) {
        for (let i = 0; i < polygons.length; i += 1) {
          const polygon = polygons[i];
          const regionData = this.tranformPolygon(
            toSourcePixels(polygon.coordinates, coordinateSpace, w, h)
          );
          if (regionData) {
            const r = this.editor.scaleRegionToFrameSize(regionData, w, h);
            if (this.editor && this.editor.RM) {
              this.editor.RM.addRegion(
                polygon.id,
                r,
                this.generateRandomTagsDescriptor(polygon.id)
              );
            }
          }
        }
      }

      // Add new region to the editor when new region is created
      this.editor.onSelectionEnd = (regionData) => {
        if (regionData && regionData.x && regionData.y) {
          const id = new Date().getTime().toString();
          const tags = this.generateRandomTagsDescriptor(id);
          const type = RegionDataType.Polygon;
          const r = new CanvasTools.Core.RegionData(
            regionData.x,
            regionData.y,
            regionData.width,
            regionData.height,
            regionData.points,
            type
          );
          this.editor.RM.addRegion(id, r, tags);
          const source = this.editor.scaleRegionToSourceSize(r, w, h);
          const { device, onAddRegion } = this.props;
          onAddRegion(device, id, this.toStoredRegion(source, w, h));
        }
      };

      this.editor.onRegionMoveEnd = (id, regionData) => {
        const source = this.editor.scaleRegionToSourceSize(regionData, w, h);
        const { device, onUpdateRegion } = this.props;
        onUpdateRegion(device, id, this.toStoredRegion(source, w, h));
      };

      this.editor.onRegionDelete = (id, regionData) => {
        const source = this.editor.scaleRegionToSourceSize(regionData, w, h);
        const { device, onDeleteRegion } = this.props;
        onDeleteRegion(device, id, this.toStoredRegion(source, w, h));
      };
    });
  };

  // Snapshot pixels -> the coordinate space the region was loaded in.
  toStoredRegion = (regionData, w, h) => {
    const { coordinateSpace } = this.props;
    return fromSourcePixels(regionData, coordinateSpace, w, h);
  };

  hasEditorDataChanged = (prevProps) => {
    const {
      polygons,
      coordinateSpace,
      device,
      onAddRegion,
      onUpdateRegion,
      onDeleteRegion,
    } = this.props;

    return (
      prevProps.polygons !== polygons ||
      prevProps.coordinateSpace !== coordinateSpace ||
      prevProps.device !== device ||
      prevProps.onAddRegion !== onAddRegion ||
      prevProps.onUpdateRegion !== onUpdateRegion ||
      prevProps.onDeleteRegion !== onDeleteRegion
    );
  };

  // eslint-disable-next-line class-methods-use-this
  loadImage = (path, onready) => {
    if (this.pendingImage) {
      this.pendingImage.onload = null;
    }

    const image = new Image();
    this.pendingImage = image;
    image.onload = (e) => {
      if (this.pendingImage === image) {
        this.pendingImage = null;
      }
      onready(e.target);
    };
    image.src = path;
  };

  // eslint-disable-next-line class-methods-use-this
  generateRandomTagsDescriptor = (id) => {
    const { Color } = CanvasTools.Core.Colors;
    const primaryTags = [new CanvasTools.Core.Tag(id, new Color('#943734'))];
    const primaryTag = primaryTags[0];
    const tags = new CanvasTools.Core.TagsDescriptor([primaryTag]);
    return tags;
  };

  // eslint-disable-next-line class-methods-use-this
  tranformPolygon = (points) => {
    if (!points || points.length === 0) return null;

    let x = -1;
    let y = -1;
    let width = -1;
    let height = -1;

    let minX = points[0].x;
    let maxX = points[0].x;
    let minY = points[0].y;
    let maxY = points[0].y;

    const p = [];
    for (let i = 0; i < points.length; i += 1) {
      // Add to array of points
      p.push(new CanvasTools.Core.Point2D(points[i].x, points[i].y));

      // Check the bounding box.
      if (points[i].x < minX) {
        minX = points[i].x;
      }
      if (points[i].x > maxX) {
        maxX = points[i].x;
      }
      if (points[i].y < minY) {
        minY = points[i].y;
      }
      if (points[i].y > maxY) {
        maxY = points[i].y;
      }
    }

    x = minX;
    y = minY;
    width = maxX - minX;
    height = maxY - minY;

    const region = new CanvasTools.Core.RegionData(
      x,
      y,
      width,
      height,
      p,
      RegionDataType.Polygon
    );
    return region;
  };

  render() {
    return (
      <div id="canvasToolsDiv">
        <div id="toolbarDiv" />
        <div id="selectionDiv">
          <div id="editorDiv" />
        </div>
      </div>
    );
  }
}

ImageCanvas.propTypes = {
  image: PropTypes.string.isRequired,
  polygons: PropTypes.array.isRequired,
  coordinateSpace: PropTypes.string,
  device: PropTypes.string,
  onAddRegion: PropTypes.func.isRequired,
  onUpdateRegion: PropTypes.func.isRequired,
  onDeleteRegion: PropTypes.func.isRequired,
};

ImageCanvas.defaultProps = {
  coordinateSpace: '',
  device: '',
};

export default ImageCanvas;
