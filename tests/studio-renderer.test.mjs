import assert from "node:assert/strict";
import test from "node:test";
import { buildTimeline, cuesAt, parseSubtitles } from "../cmd/subbed/ui/renderer.js";

test("parseSubtitles handles SRT, strips tags, and sorts by start time", () => {
    const srt = `2
00:00:03,000 --> 00:00:05,000
<i>Second</i> cue

1
00:00:00,500 --> 00:00:02,000
**First** cue
Line two
`;
    const cues = parseSubtitles(srt);
    assert.equal(cues.length, 2);
    assert.deepEqual(cues[0], { start: 0.5, end: 2.0, lines: ["First cue", "Line two"] });
    assert.deepEqual(cues[1], { start: 3.0, end: 5.0, lines: ["Second cue"] });
    assert.equal(cuesAt(cues, 1.0).length, 1);
    assert.equal(cuesAt(cues, 2.5).length, 0);
});

test("buildTimeline flattens overlapping cues into non-overlapping intervals", () => {
    const cues = [
        { start: 0, end: 2, lines: ["A"] },
        { start: 1, end: 3, lines: ["B"] },
    ];
    const { segments, frames } = buildTimeline(cues);
    assert.equal(segments.length, 3);
    assert.deepEqual(
        segments.map((s) => [s.start, s.end]),
        [
            [0, 1],
            [1, 2],
            [2, 3],
        ],
    );
    assert.equal(frames[0].length, 1);
    assert.equal(frames[1].length, 2);
    assert.equal(frames[2].length, 1);
});
