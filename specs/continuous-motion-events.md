# Motion events in continuous recording mode

Status: implemented (2026-12-06), based on `master` at c784903 (v3.15.2). The
"What the agent does today" and "Gaps" sections describe the code before this
change.

## Summary

An agent records in one of two modes: **motion** (record only when motion is
detected inside the region) or **continuous** (record 24/7). In continuous mode,
motion should still be detected inside a drawn region and published as `motion`
events on the agent's MQTT motion endpoint. Recording does not change: in
continuous mode the region never starts or stops a recording. The goal is that
customers on continuous recording still receive motion events.

Most of this already exists. Since v3.7.13 (commit 155c4a7) the agent runs pixel
motion detection in continuous mode when a region is configured, and it publishes
`motion` messages so the live view can draw its motion overlay. This spec turns
that overlay-only behaviour into a defined event contract and closes the gaps
listed below.

## What the agent does today

`computervision.ProcessMotion` (`machinery/src/computervision/main.go`):

| Mode | Region | Motion detection | MQTT `motion` message | Recording trigger |
|---|---|---|---|---|
| motion | none | runs, but the empty mask skips the loop | no | no |
| motion | drawn | yes | yes | yes, `TrySendMotion` |
| continuous | none | skipped | no | no |
| continuous | drawn | yes | yes | no (by design: the recorder doesn't read `HandleMotion` in continuous mode) |

The message is published on every keyframe whose changed-pixel count is above the
threshold:

- With a hub key: topic `kerberos/hub/<hubKey>`, QoS 2, packaged by
  `models.PackageMQTTMessage` (hub encryption applies). Payload `action: "motion"`,
  `device_id`, and `value` with `timestamp`, `width`, `height`, `mainWidth`,
  `mainHeight`, `regions` (motion boxes), `polygon` (region in frame pixels) and
  `pixelChangeThreshold`.
- Without a hub key: the plain string `motion` on `kerberos/agent/<deviceKey>`.
- Nothing is published in offline mode or when time-window/URI conditions
  (`conditions.Validate`) are not met.

hub-frontend already reads this message (`home.component.ts`: browser
notification, title blink and device motion badge; `stream.component.ts`: live
overlay), so continuous cameras with a region already show motion in the browser.

## Gaps

1. **ONVIF motion is lost in continuous mode.** With `capture.onvif_motion: "true"`,
   `onvif.dispatchEvent` only calls `communication.TrySendMotion`. In continuous
   mode nothing reads that channel, so every camera event is dropped (logged at
   debug level only). ONVIF motion is never published on MQTT in either mode.
2. **Sensitivity 0 does not turn motion off.** The hub device page says "set the
   motion sensitivity to 0 to disable motion capture entirely", but
   `ProcessMotion` maps nil, 0 and negative `pixelChangeThreshold` to the default
   of 150. A continuous camera with a region cannot opt out of motion events
   without deleting the region. **Not changed here:** "0 disables motion" was
   built once (09a697e, July 2026) and deliberately undone on 2026-08-05
   (704011c, "Restore motion threshold defaults"). The configuration loader
   also turns every value of 0 or below into 150. So 0 keeps meaning "default",
   and the hub hint is what is wrong (see [Follow-ups](#follow-ups)).
3. **Consumers can't interpret the message.** The payload doesn't say whether the
   motion came from pixel detection or the camera, or whether the agent is
   recording continuously. It also has no event identity, so a consumer gets one
   message per keyframe (about 1/s while something moves) and can't tell when one
   motion event ends and the next begins.
4. **The topic comment is stale.** `routers/mqtt/main.go` still lists
   `kerberos/{hubkey}/device/{devicekey}/motion` as a published topic. No code
   publishes it.

## Goals

- In continuous mode with a region, the agent detects motion and publishes
  `motion` events on the MQTT motion endpoint. This already works and must keep
  working.
- ONVIF camera motion is published on the same endpoint, in both modes.
- The message carries enough context for a consumer (hub, workflows, third-party
  MQTT subscribers) to group messages into events.

## Non-goals

- Motion-triggered recording in continuous mode. Continuous already records
  everything.
- Persisting motion events on the hub side. Nothing server-side subscribes to
  `kerberos/hub/<hubKey>` today (only hub-frontend). See [Follow-ups](#follow-ups).
- The legacy outputs (`outputs/` webhook, Slack, script). They are not called
  from the motion path today and stay out of scope.

## Target behaviour

| Mode | Source | Condition | Detect | Publish `motion` | Trigger recording |
|---|---|---|---|---|---|
| motion | pixel | region drawn | yes | yes | yes |
| motion | ONVIF | `onvif_motion: "true"` | camera | **yes (new)** | yes |
| continuous | pixel | region drawn | yes | yes | no |
| continuous | pixel | no region | no | no | no |
| continuous | ONVIF | `onvif_motion: "true"` | camera | **yes (new)** | no |

Offline mode and the time-window/URI conditions suppress publishing in every
row (for ONVIF too; its recording trigger keeps ignoring them, as before).
`capture.motion` keeps its current meaning: in motion mode `"false"` turns
detection off; in continuous mode it is ignored, and the region decides. A
sensitivity of 0 or below means the default (150) in both modes.

## MQTT contract

Topic, QoS and packaging stay the same (`kerberos/hub/<hubKey>`, QoS 2,
`PackageMQTTMessage`). The fallback string `motion` on `kerberos/agent/<deviceKey>`
stays the same when there is no hub key. The payload only gains fields, so
existing readers keep working:

| Field (in `value`) | Type | New | Meaning |
|---|---|---|---|
| `timestamp` | int (unix s) | | When this keyframe showed motion |
| `source` | `"pixel"` \| `"onvif"` | yes | Agent pixel detection or the camera's ONVIF event |
| `recordingMode` | `"motion"` \| `"continuous"` | yes | Whether this motion can start a recording |
| `eventId` | string | yes | Same for every message of one motion event |
| `eventStart` | int (unix s) | yes | Timestamp of the event's first message |
| `changes` | int | yes | Changed pixels in the triggering region (0 for ONVIF) |
| `width`, `height`, `mainWidth`, `mainHeight`, `regions`, `polygon`, `pixelChangeThreshold` | | | Unchanged. Left out for `source: "onvif"`, which has no boxes |

Example (continuous camera, pixel motion):

```json
{
  "action": "motion",
  "device_id": "camera-key",
  "value": {
    "timestamp": 1765024800,
    "source": "pixel",
    "recordingMode": "continuous",
    "eventId": "camera-key-pixel-1765024794",
    "eventStart": 1765024794,
    "changes": 412,
    "width": 640, "height": 360, "mainWidth": 1920, "mainHeight": 1080,
    "regions": [{ "x": 120, "y": 80, "width": 90, "height": 110 }],
    "polygon": [[{ "x": 0, "y": 0 }, { "x": 640, "y": 0 }, { "x": 640, "y": 360 }]],
    "pixelChangeThreshold": 150
  }
}
```

### Event grouping

The publish rate stays at one message per keyframe with motion, because the live
overlay depends on it. Grouping only adds identity: a new `eventId` starts when
motion arrives after at least `motionEventGap` (10 s) without motion from that
source. `eventId` is `<deviceKey>-<source>-<eventStart>`. Pixel and ONVIF
events are grouped separately, and the source in the id keeps them apart when
both start in the same second. ONVIF only reports transitions, so when the
camera reports that motion stopped, the agent records that moment (without
publishing) and the gap counts from there, not from when the motion started.
The grouping state lives in memory and resets when the agent restarts, so the
first message after a restart always starts a new event.

## Implementation

1. **`motion` package** (`machinery/src/motion`). `motion.PlanFor(config)`
   returns the pixel plan (`Detect`, `TriggerRecording`, `Threshold`,
   `Continuous`) for the target behaviour above. Nil, 0 or negative
   `pixelChangeThreshold` gives the default of 150 in both modes.
2. **Shared publisher.** `motion.Publish(mqttClient, configuration, motion.Event)`
   owns the offline and client checks, the hub/agent topic choice, packaging and
   the event grouping (one state per source, guarded by a mutex). Both the
   pixel and the ONVIF path call it.
3. **ONVIF path.** `onvif.HandleONVIFEventStream` now takes the MQTT client
   (passed from `components/kerberos.go`). `dispatchEvent` publishes every active
   motion transition with `source: "onvif"` when the time-window/URI conditions
   pass, calls `motion.Ended` on inactive transitions, and calls `TrySendMotion`
   only in motion mode with recording enabled. Before, `recording: "false"` returned
   before anything happened; now it only skips the recording trigger.
4. **Pixel path.** `ProcessMotion` follows the plan: it returns straight away
   when `Detect` is false, publishes through `motion.Publish` with the boxes and
   polygon as overlay fields, and triggers a recording only when
   `TriggerRecording` is true.
5. **Logs and comments.** The continuous log line now says motion events are
   published without triggering recordings. The stale legacy topic is gone from
   the `routers/mqtt` comment.

## Tests

- `PlanFor` table test that covers every row of the target behaviour,
  including nil, 0 and negative thresholds.
- Publisher test with a fake `mqtt.Client`: topic, payload fields, `kerberos/agent`
  fallback, nothing published offline, `eventId` kept within the gap and renewed
  after it, the gap counted from `Ended`, separate grouping per source.
- `dispatchEvent` tests: in continuous mode it publishes and doesn't call
  `TrySendMotion`; in motion mode it does both; with `recording: "false"` it
  publishes and doesn't trigger; inactive motion publishes nothing; outside the
  time window nothing is published but the trigger still fires. The fake
  client lives in `motion/motiontest`.

## Rollout and verification

- Agent-only change. hub-frontend reads `action`, `device_id` and the overlay
  fields and ignores the rest, so no frontend release is needed. ONVIF events
  have no `width`, so the live view skips the overlay for them but still shows
  the motion badge and notification. It does show the motion-debug toggle on
  an ONVIF-only camera, with nothing to draw.
- Staging: one continuous camera with a region and one with ONVIF motion. Watch
  `kerberos/hub/<hubKey>` and check that `recordingMode: "continuous"`, a stable
  `eventId` per event and the hub motion badge/notification all appear, and that
  no motion-triggered recordings show up next to the continuous segments.
- To stop motion events on a continuous camera, remove its region.

## Follow-ups

- **hub-api:** the hub device page promises that in continuous mode "motion in the
  region is still captured as triggers for search, workflows & AI". Nothing
  stores these messages today. A hub-side subscriber that persists motion events
  (by `eventId`) is needed before that promise is true.
- **hub-frontend:** both recording-mode hints say "set the motion sensitivity to
  0 to disable motion", which the agent doesn't do (0 means default). Change the
  hints to "remove the region".
- **hub-frontend:** the Events page subscribes to
  `kerberos/<userId>/device/+/motion`, which no current agent publishes. It should
  read `action: "motion"` from `kerberos/hub/<hubKey>` instead.

## Open questions

1. Is 10 s the right `motionEventGap`, or should continuous mode reuse
   `capture.postrecording` so an event lasts as long as a motion recording would?
