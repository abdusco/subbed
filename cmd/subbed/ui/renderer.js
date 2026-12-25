/**
 * Subtitle parsing, live canvas rendering, and timeline flattening for hard-coded export.
 * The same renderer draws both the live preview over <video> and the PNG frames sent to ffmpeg,
 * guaranteeing pixel-accurate WYSIWYG output.
 */

const TIMESTAMP_PATTERN = /^(?:(\d+):)?(\d{1,2}):(\d{1,2})(?:[.,](\d{1,3}))?$/;

export const FONT_FAMILIES = {
    sans: 'ui-sans-serif, system-ui, -apple-system, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif',
    serif: 'Georgia, "Times New Roman", Times, serif',
    mono: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
    rounded: '"SF Pro Rounded", "Arial Rounded MT Bold", ui-rounded, system-ui, sans-serif',
};

export const STYLE_PRESETS = {
    classic: {
        name: "Classic Box",
        fontFamily: "sans",
        fontSize: 4.6,
        bold: true,
        textColor: "#ffffff",
        bgMode: "box",
        bgColor: "#000000",
        bgOpacity: 0.72,
        outlineColor: "#000000",
        outlineWidth: 0,
        bottomMargin: 10,
        maxWidth: 88,
    },
    outline: {
        name: "Bold Outline",
        fontFamily: "sans",
        fontSize: 5.0,
        bold: true,
        textColor: "#ffffff",
        bgMode: "outline",
        bgColor: "#000000",
        bgOpacity: 0,
        outlineColor: "#000000",
        outlineWidth: 0.16,
        bottomMargin: 10,
        maxWidth: 88,
    },
    cinema: {
        name: "Cinema Yellow",
        fontFamily: "sans",
        fontSize: 4.8,
        bold: true,
        textColor: "#ffe44d",
        bgMode: "outline",
        bgColor: "#000000",
        bgOpacity: 0,
        outlineColor: "#000000",
        outlineWidth: 0.14,
        bottomMargin: 10,
        maxWidth: 88,
    },
    minimal: {
        name: "Clean Shadow",
        fontFamily: "sans",
        fontSize: 4.6,
        bold: false,
        textColor: "#ffffff",
        bgMode: "shadow",
        bgColor: "#000000",
        bgOpacity: 0,
        outlineColor: "#000000",
        outlineWidth: 0,
        bottomMargin: 10,
        maxWidth: 88,
    },
};

export function parseTimestamp(text) {
    const match = TIMESTAMP_PATTERN.exec(String(text ?? "").trim());
    if (!match) return null;
    const [, hours = "0", minutes, seconds, fraction = "0"] = match;
    return Number(hours) * 3600 + Number(minutes) * 60 + Number(seconds) + Number(fraction.padEnd(3, "0")) / 1000;
}

function cleanLine(line) {
    return line
        .replace(/<\/?(i|b|u|em|strong|font[^>]*)>/gi, "")
        .replace(/\{\\[^}]*\}/g, "")
        .replace(/\*\*(.+?)\*\*/g, "$1")
        .replace(/(?<!\*)\*(?!\*)(.+?)(?<!\*)\*(?!\*)/g, "$1")
        .trim();
}

export function parseSubtitles(content) {
    const cues = [];
    const normalized = String(content ?? "")
        .replace(/^\uFEFF/, "")
        .replace(/\r\n?/g, "\n");

    for (const block of normalized.split(/\n\s*\n/)) {
        const lines = block.split("\n").map((l) => l.trim());
        const timeLine = lines.findIndex((l) => l.includes("-->"));
        if (timeLine < 0) continue;
        const [start, end] = lines[timeLine]
            .split("-->")
            .map((part) => parseTimestamp(part.trim().split(/\s+/)[0] ?? ""));
        const text = lines
            .slice(timeLine + 1)
            .map(cleanLine)
            .filter(Boolean);
        if (start === null || end === null || end <= start || !text.length) continue;
        cues.push({ start, end, lines: text });
    }
    return cues.sort((a, b) => a.start - b.start);
}

export function cuesAt(cues, time) {
    let low = 0;
    let high = cues.length - 1;
    let candidate = -1;
    while (low <= high) {
        const mid = (low + high) >> 1;
        if (cues[mid].start <= time) {
            candidate = mid;
            low = mid + 1;
        } else {
            high = mid - 1;
        }
    }
    const showing = [];
    for (let i = candidate; i >= 0 && i > candidate - 8; i--) {
        if (time <= cues[i].end) showing.unshift(cues[i]);
    }
    return showing;
}

/**
 * Flatten possibly overlapping cues into sorted, non-overlapping visual intervals.
 * Returns { segments: [{ start, end, image_index }], frames: [Cue[]] }.
 */
export function buildTimeline(cues) {
    if (!cues.length) return { segments: [], frames: [] };
    const points = new Set();
    for (const cue of cues) {
        points.add(cue.start);
        points.add(cue.end);
    }
    const sorted = Array.from(points).sort((a, b) => a - b);
    const segments = [];
    const frames = [];

    for (let i = 0; i < sorted.length - 1; i++) {
        const start = sorted[i];
        const end = sorted[i + 1];
        if (end - start <= 0.002) continue;
        const mid = (start + end) / 2;
        const active = cues.filter((c) => c.start <= mid && c.end >= mid);
        if (!active.length) continue;
        const imageIndex = frames.length;
        frames.push(active);
        segments.push({ start, end, image_index: imageIndex });
    }
    return { segments, frames };
}

function hexToRgba(hex, alpha) {
    const clean = String(hex || "#000000").replace("#", "");
    const full = clean.length === 3 ? clean.split("").map((c) => c + c).join("") : clean.padEnd(6, "0");
    const r = parseInt(full.slice(0, 2), 16) || 0;
    const g = parseInt(full.slice(2, 4), 16) || 0;
    const b = parseInt(full.slice(4, 6), 16) || 0;
    return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}

function wrapGreedy(ctx, words, maxWidth) {
    const lines = [];
    let current = "";
    for (const word of words) {
        const candidate = current ? `${current} ${word}` : word;
        if (current && ctx.measureText(candidate).width > maxWidth) {
            lines.push(current);
            current = word;
        } else {
            current = candidate;
        }
    }
    if (current) lines.push(current);
    return lines;
}

// Wrap a line cleanly and balance line lengths so trailing words don't end up alone on a line.
function wrapLine(ctx, text, maxWidth) {
    const totalWidth = ctx.measureText(text).width;
    if (totalWidth <= maxWidth) return [text];
    const words = text.split(/\s+/).filter(Boolean);
    const greedy = wrapGreedy(ctx, words, maxWidth);
    const targetLines = greedy.length;
    if (targetLines <= 1) return greedy;

    // Binary search for the smallest width that still fits in targetLines for balanced wrapping.
    let low = totalWidth / targetLines;
    let high = maxWidth;
    let best = greedy;
    for (let step = 0; step < 8; step++) {
        const mid = (low + high) / 2;
        const attempt = wrapGreedy(ctx, words, mid);
        if (attempt.length <= targetLines) {
            best = attempt;
            high = mid;
        } else {
            low = mid;
        }
    }
    return best;
}

function drawRoundedRect(ctx, x, y, w, h, r) {
    const radius = Math.min(r, w / 2, h / 2);
    ctx.beginPath();
    ctx.moveTo(x + radius, y);
    ctx.arcTo(x + w, y, x + w, y + h, radius);
    ctx.arcTo(x + w, y + h, x, y + h, radius);
    ctx.arcTo(x, y + h, x, y, radius);
    ctx.arcTo(x, y, x + w, y, radius);
    ctx.closePath();
    ctx.fill();
}

/**
 * Draw active subtitle cues onto a canvas of size (width x height) using the chosen style.
 */
export function renderCuesToCanvas(ctx, width, height, cues, style) {
    ctx.clearRect(0, 0, width, height);
    if (!cues || !cues.length || width <= 0 || height <= 0) return;

    // Scale font relative to height on landscape videos, and relative to width on portrait videos
    // so text stays cleanly proportioned without awkward wrapping on 9:16 clips.
    const refHeight = width < height ? Math.min(height, width * 0.85) : height;
    const fontSize = Math.max(12, Math.round(refHeight * (style.fontSize / 100)));
    const family = FONT_FAMILIES[style.fontFamily] || FONT_FAMILIES.sans;
    const weight = style.bold ? "700" : "500";
    const lineHeight = Math.round(fontSize * 1.32);
    const maxWidth = width * ((style.maxWidth || 88) / 100);

    ctx.save();
    ctx.font = `${weight} ${fontSize}px ${family}`;
    ctx.textAlign = "center";
    ctx.textBaseline = "middle";
    ctx.lineJoin = "round";
    ctx.miterLimit = 2;

    const allLines = [];
    for (const cue of cues) {
        for (const raw of cue.lines) {
            for (const wrapped of wrapLine(ctx, raw, maxWidth)) {
                allLines.push(wrapped);
            }
        }
    }
    if (!allLines.length) {
        ctx.restore();
        return;
    }

    const widths = allLines.map((line) => ctx.measureText(line).width);
    const blockWidth = Math.max(...widths);
    const blockHeight = allLines.length * lineHeight;
    const padX = Math.round(fontSize * 0.5);
    const padY = Math.round(fontSize * 0.25);

    const marginPx = Math.round(height * ((style.bottomMargin ?? 7) / 100));
    const blockBottom = Math.max(blockHeight + padY * 2 + 8, height - marginPx);
    const blockTop = blockBottom - blockHeight;

    // Background box
    if (style.bgMode === "box" && (style.bgOpacity ?? 0) > 0) {
        ctx.fillStyle = hexToRgba(style.bgColor || "#000000", style.bgOpacity);
        drawRoundedRect(
            ctx,
            width / 2 - blockWidth / 2 - padX,
            blockTop - padY,
            blockWidth + padX * 2,
            blockHeight + padY * 2,
            Math.round(fontSize * 0.28),
        );
    }

    // Shadow
    if (style.bgMode === "shadow" || style.bgMode === "outline") {
        ctx.shadowColor = "rgba(0, 0, 0, 0.85)";
        ctx.shadowBlur = style.bgMode === "shadow" ? Math.round(fontSize * 0.24) : Math.round(fontSize * 0.12);
        ctx.shadowOffsetX = 0;
        ctx.shadowOffsetY = Math.round(fontSize * 0.06);
    }

    const strokePx = style.bgMode === "outline" || (style.outlineWidth ?? 0) > 0
        ? Math.max(0, fontSize * (style.outlineWidth || 0))
        : 0;

    for (let i = 0; i < allLines.length; i++) {
        const line = allLines[i];
        const y = blockTop + i * lineHeight + lineHeight / 2;
        if (strokePx > 0) {
            ctx.strokeStyle = style.outlineColor || "#000000";
            ctx.lineWidth = strokePx;
            ctx.strokeText(line, width / 2, y);
        }
        ctx.fillStyle = style.textColor || "#ffffff";
        ctx.fillText(line, width / 2, y);
    }

    ctx.restore();
}

/**
 * Render an array of cue-sets into PNG Blobs at the video's native resolution.
 */
export async function renderFramesToPNGs(width, height, frames, style) {
    const canvas = document.createElement("canvas");
    canvas.width = width;
    canvas.height = height;
    const ctx = canvas.getContext("2d");
    const blobs = [];

    for (const cues of frames) {
        renderCuesToCanvas(ctx, width, height, cues, style);
        const blob = await new Promise((resolve, reject) => {
            canvas.toBlob((b) => (b ? resolve(b) : reject(new Error("Canvas PNG render failed"))), "image/png");
        });
        blobs.push(blob);
    }
    return blobs;
}
