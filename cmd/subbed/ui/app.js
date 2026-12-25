import {
    STYLE_PRESETS,
    buildTimeline,
    cuesAt,
    parseSubtitles,
    renderCuesToCanvas,
    renderFramesToPNGs,
} from "./renderer.js";

const $ = (id) => document.getElementById(id);

const state = {
    server: null,
    activeTrackId: "",
    activeCues: [],
    editorDirty: false,
    loadedSourceKey: "",
    resolutionsKey: "",
    style: { ...STYLE_PRESETS.classic },
    activePreset: "classic",
    renderingHard: false,
    pollTimer: 0,
    toastTimer: 0,
};

const SAMPLE_CUE = [{ start: 0, end: 999999, lines: ["Sample subtitle preview", "Second line of dialogue"] }];

function showToast(msg) {
    const el = $("toast");
    el.textContent = msg;
    el.classList.remove("hidden");
    clearTimeout(state.toastTimer);
    state.toastTimer = setTimeout(() => el.classList.add("hidden"), 3500);
}

async function api(path, options) {
    const res = await fetch(path, options);
    const body = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(body.error || `HTTP ${res.status}`);
    return body;
}

function formatDuration(seconds) {
    if (!seconds || !Number.isFinite(seconds)) return "";
    const s = Math.round(seconds);
    const m = Math.floor(s / 60);
    const r = s % 60;
    return `${m}:${String(r).padStart(2, "0")}`;
}

function formatSize(bytes) {
    if (!bytes) return "";
    if (bytes < 1024) return `${bytes} B`;
    if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
    return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

// ---- Canvas overlay sizing & live preview ----

function syncOverlayRect() {
    const video = $("video");
    const canvas = $("overlay");
    const wrap = $("player-wrap");
    if (!video || !canvas || !wrap || !video.videoWidth || !video.videoHeight) return;

    // Fit both layers to the actual picture, excluding the letterbox area.
    const scale = Math.min(wrap.clientWidth / video.videoWidth, wrap.clientHeight / video.videoHeight);
    video.style.width = canvas.style.width = `${video.videoWidth * scale}px`;
    video.style.height = canvas.style.height = `${video.videoHeight * scale}px`;

    if (canvas.width !== video.videoWidth || canvas.height !== video.videoHeight) {
        canvas.width = video.videoWidth;
        canvas.height = video.videoHeight;
    }
    drawPreview();
}

function drawPreview() {
    const video = $("video");
    const canvas = $("overlay");
    if (!video || !canvas || !canvas.width || !canvas.height) return;
    const ctx = canvas.getContext("2d");
    let cues = cuesAt(state.activeCues, video.currentTime || 0);
    if (!cues.length && $("preview-sample").checked) {
        cues = SAMPLE_CUE;
    }
    renderCuesToCanvas(ctx, canvas.width, canvas.height, cues, state.style);
}

// ---- Style controls ----

function initStyleControls() {
    const presetsEl = $("preset-buttons");
    for (const [key, preset] of Object.entries(STYLE_PRESETS)) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "preset-btn";
        btn.dataset.preset = key;
        btn.textContent = preset.name;
        btn.addEventListener("click", () => {
            state.style = { ...preset };
            state.activePreset = key;
            syncStyleInputs();
            drawPreview();
        });
        presetsEl.appendChild(btn);
    }

    const bind = (id, handler) => {
        $(id).addEventListener("input", () => {
            state.activePreset = "";
            handler($(id));
            syncStyleInputs();
            drawPreview();
        });
    };

    bind("style-font", (el) => (state.style.fontFamily = el.value));
    bind("style-size", (el) => (state.style.fontSize = Number(el.value)));
    bind("style-margin", (el) => (state.style.bottomMargin = Number(el.value)));
    bind("style-bgmode", (el) => {
        state.style.bgMode = el.value;
        if (el.value === "box" && !state.style.bgOpacity) state.style.bgOpacity = 0.72;
        if (el.value === "outline" && !state.style.outlineWidth) state.style.outlineWidth = 0.16;
    });
    bind("style-color", (el) => (state.style.textColor = el.value));
    bind("style-accent-color", (el) => {
        if (state.style.bgMode === "box") state.style.bgColor = el.value;
        else state.style.outlineColor = el.value;
    });
    bind("style-opacity", (el) => (state.style.bgOpacity = Number(el.value)));
    bind("style-outline", (el) => (state.style.outlineWidth = Number(el.value)));
    bind("style-bold", (el) => (state.style.bold = el.checked));
    $("preview-sample").addEventListener("change", drawPreview);

    syncStyleInputs();
}

function syncStyleInputs() {
    const s = state.style;
    $("style-font").value = s.fontFamily;
    $("style-size").value = String(s.fontSize);
    $("style-size-out").textContent = `${s.fontSize.toFixed(1)}%`;
    $("style-margin").value = String(s.bottomMargin);
    $("style-margin-out").textContent = `${s.bottomMargin}%`;
    $("style-bgmode").value = s.bgMode;
    $("style-color").value = s.textColor;
    $("style-accent-color").value = s.bgMode === "box" ? s.bgColor : s.outlineColor;
    $("style-opacity").value = String(s.bgOpacity);
    $("style-opacity-out").textContent = `${Math.round(s.bgOpacity * 100)}%`;
    $("style-outline").value = String(s.outlineWidth);
    $("style-outline-out").textContent = s.outlineWidth.toFixed(2);
    $("style-bold").checked = Boolean(s.bold);

    $("box-opacity-field").classList.toggle("hidden", s.bgMode !== "box");
    $("outline-width-field").classList.toggle("hidden", s.bgMode !== "outline");

    for (const btn of $("preset-buttons").querySelectorAll(".preset-btn")) {
        btn.classList.toggle("active", btn.dataset.preset === state.activePreset);
        btn.setAttribute("aria-pressed", String(btn.dataset.preset === state.activePreset));
    }
}

// ---- Tracks & Editor ----

function getActiveTrack() {
    return state.server?.tracks.find((t) => t.id === state.activeTrackId) ?? null;
}

function selectTrack(id, { forceEditor = false } = {}) {
    state.activeTrackId = id;
    const track = getActiveTrack();
    if (track && (forceEditor || !state.editorDirty)) {
        $("srt-editor").value = track.content;
        state.editorDirty = false;
        $("editor-status").textContent = `${track.label} (${track.language})`;
    } else if (!track) {
        if (!state.editorDirty) $("srt-editor").value = "";
        $("editor-status").textContent = "";
    }
    state.activeCues = parseSubtitles($("srt-editor").value);
    renderTracks();
    updateButtons();
    drawPreview();
}

function renderTracks() {
    const list = $("tracks-list");
    const tracks = state.server?.tracks ?? [];
    list.innerHTML = "";
    if (!tracks.length) {
        const empty = document.createElement("span");
        empty.className = "hint";
        empty.textContent = "Transcribe the audio, upload subtitles or start a blank track below.";
        list.appendChild(empty);
        return;
    }

    for (const t of tracks) {
        const chip = document.createElement("div");
        chip.className = `track-chip${t.id === state.activeTrackId ? " active" : ""}`;
        chip.addEventListener("click", () => selectTrack(t.id, { forceEditor: true }));

        const text = document.createElement("span");
        text.textContent = `${t.label} (${t.language.toUpperCase()})`;
        chip.appendChild(text);

        const del = document.createElement("button");
        del.type = "button";
        del.className = "del";
        del.title = "Delete track";
        del.textContent = "×";
        del.addEventListener("click", async (e) => {
            e.stopPropagation();
            try {
                await api(`/api/tracks/${t.id}`, { method: "DELETE" });
                if (state.activeTrackId === t.id) {
                    state.activeTrackId = "";
                    state.editorDirty = false;
                }
                await refreshState();
            } catch (err) {
                showToast(err.message);
            }
        });
        chip.appendChild(del);
        list.appendChild(chip);
    }
}

function renderExports() {
    const list = $("exports-list");
    const items = state.server?.exports ?? [];
    list.innerHTML = "";
    for (const item of items) {
        const row = document.createElement("div");
        row.className = "export-item";

        const info = document.createElement("div");
        info.className = "export-info";
        const name = document.createElement("span");
        name.className = "export-name";
        name.textContent = `${item.name} (${item.kind.toUpperCase()}${item.size_bytes ? " · " + formatSize(item.size_bytes) : ""})`;
        const path = document.createElement("span");
        path.className = "export-path";
        path.textContent = `Saved to: ${item.saved_path}`;
        info.append(name, path);

        const dl = document.createElement("a");
        dl.className = "btn btn-small";
        dl.href = item.download_url;
        dl.download = item.name;
        dl.textContent = "Download";

        row.append(info, dl);
        list.appendChild(row);
    }
}

function populateLanguages(languages) {
    const trSelect = $("transcribe-lang");
    const tlSelect = $("translate-lang");
    if (tlSelect.options.length > 0) return;

    for (const lang of languages) {
        const o1 = document.createElement("option");
        o1.value = lang.code;
        o1.textContent = `${lang.name} (${lang.code})`;
        trSelect.appendChild(o1);

        const o2 = document.createElement("option");
        o2.value = lang.code;
        o2.textContent = `${lang.name} (${lang.code})`;
        tlSelect.appendChild(o2);
    }
    tlSelect.value = "tr";
}

function populateResolutions(resolutions, selectedHeight) {
    const key = JSON.stringify(resolutions || []);
    if (state.resolutionsKey === key) return;
    state.resolutionsKey = key;

    for (const id of ["resolution-select", "quality-select"]) {
        const sel = $(id);
        sel.innerHTML = "";
        if (resolutions && resolutions.length > 0) {
            for (const r of resolutions) {
                const opt = document.createElement("option");
                opt.value = String(r.height);
                const size = r.filesize ? ` · ~${formatSize(r.filesize)}` : "";
                opt.textContent = `${r.label}${size}`;
                sel.appendChild(opt);
            }
        }
        const best = document.createElement("option");
        best.value = "0";
        best.textContent = "Best available";
        sel.appendChild(best);

        sel.value = selectedHeight ? String(selectedHeight) : (resolutions?.[0] ? String(resolutions[0].height) : "0");
    }
}

function updateButtons() {
    const s = state.server;
    const ready = s?.video_status === "ready";
    const taskRunning = s?.task?.status === "running" || state.renderingHard;
    const hasTrack = Boolean(getActiveTrack());
    const hasAnyTrack = (s?.tracks?.length ?? 0) > 0;
    const hasKey = Boolean(s?.has_api_key);

    $("api-key-warning").classList.toggle("hidden", hasKey);
    $("btn-transcribe").disabled = !ready || !hasKey || taskRunning;
    $("btn-translate").disabled = !ready || !hasKey || !hasTrack || taskRunning;
    $("btn-export-hard").disabled = !ready || !hasTrack || taskRunning;
    $("btn-export-soft").disabled = !ready || !hasAnyTrack || taskRunning;
    $("btn-export-srt").disabled = !hasTrack;
    $("btn-save-srt").disabled = !hasTrack || !state.editorDirty;
}

// ---- State polling ----

async function refreshState() {
    const prevTrackCount = state.server?.tracks?.length ?? 0;
    const prevTaskStatus = state.server?.task?.status ?? "";
    const s = await api("/api/state");
    state.server = s;

    $("out-dir-badge").textContent = `Out: ${s.out_dir}`;
    $("out-dir-badge").title = `Exports are saved to ${s.out_dir}`;
    $("export-hint").textContent = `Saves to ${s.out_dir}`;
    if (s.source && document.activeElement !== $("source-input")) {
        $("source-input").value = s.source;
    }
    populateLanguages(s.languages || []);

    // Video status
    $("video-title").title = s.title || "";
    const banner = $("video-banner");
    banner.classList.toggle("hidden", s.video_status !== "error");
    if (s.video_status === "error") banner.textContent = s.video_error || "Failed to load video";

    $("stage-empty").classList.toggle("hidden", s.video_status !== "idle" && s.video_status !== "error");
    $("stage-select").classList.toggle("hidden", s.video_status !== "select");
    $("stage-loading").classList.toggle("hidden", s.video_status !== "probing" && s.video_status !== "downloading");
    $("player-wrap").classList.toggle("hidden", s.video_status !== "ready");

    populateResolutions(s.resolutions, s.selected_height);

    const hasResolutions = (s.resolutions?.length ?? 0) > 1;
    $("quality-switch").classList.toggle("hidden", s.video_status !== "ready" || !hasResolutions);

    if (s.video_status === "probing") {
        $("download-progress").removeAttribute("value");
        $("download-label").textContent = "Fetching available resolutions...";
        $("video-title").textContent = "Loading video info...";
        $("video-meta").textContent = "";
    } else if (s.video_status === "select") {
        $("video-title").textContent = s.title || "Ready to download";
        document.title = s.title ? `${s.title} – subbed studio` : "subbed studio";
        $("video-meta").textContent = "";
        const thumb = $("select-thumb");
        if (s.thumbnail) {
            thumb.src = s.thumbnail;
            thumb.classList.remove("hidden");
        } else {
            thumb.classList.add("hidden");
        }
    } else if (s.video_status === "downloading") {
        const pct = Math.round((s.download_progress || 0) * 100);
        $("download-progress").value = pct;
        $("download-label").textContent = pct > 0 ? `Downloading video (${pct}%)...` : "Downloading video...";
        $("video-title").textContent = s.title || "Downloading...";
        $("video-meta").textContent = "";
    } else if (s.video_status === "ready") {
        $("video-title").textContent = s.title || "Loaded video";
        document.title = s.title ? `${s.title} – subbed studio` : "subbed studio";
        const parts = [];
        if (s.info?.width && s.info?.height) parts.push(`${s.info.width}×${s.info.height}`);
        if (s.info?.duration) parts.push(formatDuration(s.info.duration));
        $("video-meta").textContent = parts.join(" · ");

        const key = `${s.source}|${s.selected_height}|${s.info?.width}x${s.info?.height}|${s.info?.duration}`;
        if (state.loadedSourceKey !== key) {
            state.loadedSourceKey = key;
            const video = $("video");
            video.src = `/api/video?v=${Date.now()}`;
            video.load();
        }
    }

    // Track selection: auto-pick newly added track (e.g. after transcribe/translate)
    if (s.tracks.length > prevTrackCount) {
        const newest = s.tracks[s.tracks.length - 1];
        selectTrack(newest.id, { forceEditor: true });
    } else if (!state.activeTrackId && s.tracks.length > 0) {
        selectTrack(s.tracks[0].id, { forceEditor: true });
    } else if (state.activeTrackId && !s.tracks.some((t) => t.id === state.activeTrackId)) {
        selectTrack(s.tracks[0]?.id ?? "", { forceEditor: true });
    } else {
        renderTracks();
    }

    // Task status
    const taskCard = $("task-card");
    if (s.task) {
        taskCard.classList.remove("hidden");
        const pct = Math.round((s.task.progress || 0) * 100);
        $("task-stage").textContent = s.task.stage || s.task.kind;
        $("task-percent").textContent = s.task.status === "done"
            ? (s.task.cost_usd ? `Done ($${s.task.cost_usd.toFixed(4)})` : "Done")
            : s.task.status === "error"
              ? "Failed"
              : `${pct}%`;
        $("task-progress").value = pct;
        const errEl = $("task-error");
        errEl.classList.toggle("hidden", !s.task.error);
        errEl.textContent = s.task.error || "";

        if (prevTaskStatus === "running" && s.task.status === "done") {
            showToast(`${s.task.kind} finished`);
        }
    } else {
        taskCard.classList.add("hidden");
    }

    renderExports();
    updateButtons();

    const shouldPoll =
        s.video_status === "probing" || s.video_status === "downloading" || s.task?.status === "running";
    clearTimeout(state.pollTimer);
    if (shouldPoll) {
        state.pollTimer = setTimeout(refreshState, 600);
    }
}

// ---- Actions ----

async function saveEditorIfDirty() {
    const track = getActiveTrack();
    if (!track || !state.editorDirty) return;
    await api(`/api/tracks/${track.id}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ content: $("srt-editor").value }),
    });
    state.editorDirty = false;
    $("editor-status").textContent = `Saved · ${track.label}`;
    await refreshState();
}

async function exportHardCoded() {
    const track = getActiveTrack();
    const info = state.server?.info;
    if (!track || !info?.width || !info?.height) return;

    await saveEditorIfDirty();
    const cues = parseSubtitles($("srt-editor").value);
    if (!cues.length) {
        showToast("Subtitle track has no valid cues");
        return;
    }

    state.renderingHard = true;
    updateButtons();
    $("task-card").classList.remove("hidden");
    $("task-stage").textContent = "Rendering subtitle frames...";
    $("task-percent").textContent = "0%";
    $("task-progress").value = 0;
    $("task-error").classList.add("hidden");

    try {
        const { segments, frames } = buildTimeline(cues);
        const blobs = await renderFramesToPNGs(info.width, info.height, frames, state.style);

        const form = new FormData();
        form.append("language", track.language);
        form.append("whatsapp", $("export-whatsapp").checked ? "true" : "false");
        form.append("segments", JSON.stringify(segments));
        blobs.forEach((blob, idx) => form.append(`frame_${idx}`, blob, `cue_${idx}.png`));

        $("task-stage").textContent = "Uploading frames to ffmpeg...";
        await api("/api/export/hard", { method: "POST", body: form });
        state.renderingHard = false;
        await refreshState();
    } catch (err) {
        state.renderingHard = false;
        updateButtons();
        showToast(err.message);
    }
}

// ---- Init ----

window.addEventListener("DOMContentLoaded", () => {
    initStyleControls();

    const video = $("video");
    video.addEventListener("loadedmetadata", syncOverlayRect);
    video.addEventListener("timeupdate", drawPreview);
    video.addEventListener("seeked", drawPreview);
    video.addEventListener("play", drawPreview);
    video.addEventListener("pause", drawPreview);
    new ResizeObserver(syncOverlayRect).observe($("player-wrap"));
    window.addEventListener("resize", syncOverlayRect);

    $("load-form").addEventListener("submit", async (e) => {
        e.preventDefault();
        const source = $("source-input").value.trim();
        if (!source) return;
        try {
            state.activeTrackId = "";
            state.editorDirty = false;
            state.loadedSourceKey = "";
            state.resolutionsKey = "";
            await api("/api/load", {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify({ source }),
            });
            await refreshState();
        } catch (err) {
            showToast(err.message);
        }
    });

    const triggerDownload = async (selectId) => {
        const maxHeight = Number($(selectId).value) || 0;
        try {
            await api("/api/download", {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify({ max_height: maxHeight }),
            });
            await refreshState();
        } catch (err) {
            showToast(err.message);
        }
    };

    $("btn-download").addEventListener("click", () => triggerDownload("resolution-select"));
    $("btn-redownload").addEventListener("click", () => triggerDownload("quality-select"));

    $("file-upload").addEventListener("change", async (e) => {
        const file = e.target.files?.[0];
        if (!file) return;
        const guessed = file.name.match(/(?<![a-z])([a-z]{2})(?=\.(srt|vtt)$)/i)?.[1]?.toLowerCase() || "en";
        const language = prompt("Language code for this subtitle (e.g. en, tr, es):", guessed);
        e.target.value = "";
        if (!language) return;

        const form = new FormData();
        form.append("language", language.trim().toLowerCase());
        form.append("file", file);
        try {
            const added = await api("/api/tracks", { method: "POST", body: form });
            await refreshState();
            selectTrack(added.id, { forceEditor: true });
            showToast(`Added ${added.label} subtitle`);
        } catch (err) {
            showToast(err.message);
        }
    });

    $("btn-transcribe").addEventListener("click", async () => {
        try {
            await api("/api/transcribe", {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify({ source_language: $("transcribe-lang").value }),
            });
            await refreshState();
        } catch (err) {
            showToast(err.message);
        }
    });

    $("btn-translate").addEventListener("click", async () => {
        const track = getActiveTrack();
        if (!track) return;
        try {
            await saveEditorIfDirty();
            await api("/api/translate", {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify({ track_id: track.id, target_language: $("translate-lang").value }),
            });
            await refreshState();
        } catch (err) {
            showToast(err.message);
        }
    });

    $("srt-editor").addEventListener("input", () => {
        state.editorDirty = true;
        state.activeCues = parseSubtitles($("srt-editor").value);
        $("editor-status").textContent = `Unsaved (${state.activeCues.length} cues)`;
        updateButtons();
        drawPreview();
    });

    $("btn-save-srt").addEventListener("click", async () => {
        try {
            await saveEditorIfDirty();
            showToast("Subtitles saved");
        } catch (err) {
            showToast(err.message);
        }
    });

    $("btn-new-srt").addEventListener("click", async () => {
        const lang = prompt("Language code for the new track (e.g. en, tr, es):", "en");
        if (!lang) return;
        const starter = "1\n00:00:00,500 --> 00:00:03,000\nYour subtitle here\n";
        try {
            const added = await api("/api/tracks", {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify({ language: lang.trim().toLowerCase(), content: starter }),
            });
            await refreshState();
            selectTrack(added.id, { forceEditor: true });
        } catch (err) {
            showToast(err.message);
        }
    });

    $("btn-export-hard").addEventListener("click", exportHardCoded);

    $("btn-export-soft").addEventListener("click", async () => {
        try {
            await saveEditorIfDirty();
            await api("/api/export/soft", {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify({ whatsapp: $("export-whatsapp").checked }),
            });
            await refreshState();
        } catch (err) {
            showToast(err.message);
        }
    });

    $("btn-export-srt").addEventListener("click", async () => {
        const track = getActiveTrack();
        if (!track) return;
        try {
            await saveEditorIfDirty();
            const item = await api("/api/export/srt", {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify({ track_id: track.id }),
            });
            await refreshState();
            showToast(`Saved ${item.name}`);
            // Also trigger a browser download automatically
            const a = document.createElement("a");
            a.href = item.download_url;
            a.download = item.name;
            a.click();
        } catch (err) {
            showToast(err.message);
        }
    });

    refreshState();
});
