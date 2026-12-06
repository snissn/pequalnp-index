// Dedicated Web Worker for Formal Papers TreeDB WASM + OPFS search engine.
// Load the OPFS filesystem adapter BEFORE Go's wasm_exec.js reads globalThis.fs.
"use strict";
importScripts("./opfs.js");

const DEFAULT_STORE = "formal-papers-v1";
const DB_DIR = "/db";
const MARKER_PATH = "/db/.pack-sha256";
const META_MARKER_PATH = "/db/.meta-sha256";
const RANGE_CACHE_DIR = "treedb-range-cache-v1";
const DEFAULT_BLOCK_SIZE = 131072; // 128 KiB
const RECENT_WINDOW_MS = 3000;
const RECENT_RING_MAX = 64;
const STATUS_PUSH_INTERVAL_MS = 120;
const TAR_BLOCK = 512;
const MAX_META_BYTES = 1024 * 1024; // 1 MiB cap for PAX / GNU longname headers

let mount = null;
let mountedStore = null;
let wasmPromise = null;
let dbOpened = false;
let terminalError = null;
let rejectActive = null;
let chain = Promise.resolve();

// Lazy-range OPFS block cache state
let cacheMode = "full-pack"; // "lazy-range" | "full-pack"
let rangeBlockSize = DEFAULT_BLOCK_SIZE;
let rangeCacheDirHandle = null;
let rangeSegments = []; // [{ path, url, size, blocks, sha256, slug, cacheHandle, bitsHandle, bitmap, lastAccess, recentRing, generation }]
let rangeSegmentByPath = new Map();
const inFlightBlocks = new Map();
let cachedIndexBytes = 0;
let cachedIndexDbBytes = 0;
let rangeStats = { hits: 0, misses: 0, netBytes: 0 };
let queryTelemetry = { hits: 0, misses: 0, netBytes: 0, recentBySeg: new Map() };
let statusPushTimer = null;
let lastStatusPushAt = 0;
let lastHydrateContext = null;

function appendVersionParam(url, sha) {
    if (!url || !sha) return url;
    try {
        const u = new URL(url, self.location.href);
        if (!u.searchParams.has("v")) {
            u.searchParams.set("v", String(sha).slice(0, 12));
        }
        return u.href;
    } catch (_) {
        const sep = url.includes("?") ? "&" : "?";
        return `${url}${sep}v=${encodeURIComponent(String(sha).slice(0, 12))}`;
    }
}

function isLikelyStaleIndexError(err) {
    if (!err) return false;
    if (err.customCode === "STALE_INDEX") return true;
    const msg = err.message || String(err);
    return /corrupt value-log|value-log.*corrupt|unexpected EOF|Short HTTP 206|HTTP 416|HTTP 404|ETag changed|size changed|remote index updated|STALE_INDEX/i.test(msg);
}

async function autoRehydrateFromManifest(reason) {
    if (!lastHydrateContext || !lastHydrateContext.manifestUrl) {
        return false;
    }
    const manifestUrl = lastHydrateContext.manifestUrl;
    postMessage({ type: "index_stale", reason: String(reason || "stale index") });

    const resp = await fetch(manifestUrl, { cache: "no-store" });
    if (!resp.ok) {
        return false;
    }
    const freshManifest = await resp.json();
    const resolveRel = (raw) => {
        if (!raw) return "";
        try {
            return new URL(raw, manifestUrl).href;
        } catch (_) {
            return String(raw);
        }
    };
    const freshMetaSha = String(freshManifest.meta_sha256 || "").trim();
    const freshPackSha = String(freshManifest.pack_sha256 || "").trim();
    const freshMetaUrl = freshManifest.meta_file ? resolveRel(freshManifest.meta_file) : "";
    const freshPackUrl = freshManifest.pack_file ? resolveRel(freshManifest.pack_file) : "";
    const freshRemoteSegments = Array.isArray(freshManifest.remote_segments)
        ? freshManifest.remote_segments.map(seg => ({
            path: seg.path,
            url: resolveRel(seg.url),
            size: Number(seg.size) || 0,
            blocks: Number(seg.blocks) || 0,
            sha256: String(seg.sha256 || "")
        }))
        : [];

    const shaChanged =
        (freshMetaSha && freshMetaSha !== lastHydrateContext.metaSha256) ||
        (freshPackSha && freshPackSha !== lastHydrateContext.packSha256);

    if (!shaChanged) {
        // Same manifest SHA, so a local cached block or index file was corrupted; wipe vlog cache and force re-hydrate.
        await handleClearValueLogCache();
    }

    const hydrateRes = await handleHydrate({
        store: lastHydrateContext.store,
        manifestUrl,
        packUrl: freshPackUrl,
        sha256: freshPackSha,
        forceFullPack: lastHydrateContext.forceFullPack,
        metaUrl: freshMetaUrl,
        metaSha256: freshMetaSha,
        metaBytes: Number(freshManifest.meta_bytes) || 0,
        blockSize: Number(freshManifest.block_size) || DEFAULT_BLOCK_SIZE,
        remoteSegments: freshRemoteSegments,
        force: !shaChanged
    });

    postMessage({
        type: "index_rehydrated",
        manifest: hydrateRes?.manifest || null,
        fileManifest: freshManifest,
        cacheStatus: hydrateRes?.cacheStatus || buildCacheStatus(),
        shaChanged
    });
    return true;
}

const utf8Decoder = new TextDecoder("utf-8");

function isTransientLockError(err) {
    const code = err?.code || "";
    const domName = err?.domName || err?.name || "";
    const msg = err?.message || String(err);
    return (
        code === "EBUSY" ||
        domName === "NoModificationAllowedError" ||
        /already has an owner|Access Handles cannot be created/i.test(msg)
    );
}

function classifyError(err) {
    const code = err?.code || "";
    const domName = err?.domName || err?.name || "";
    const msg = err?.message || String(err);

    if (isTransientLockError(err)) {
        return {
            code: "OPFS_BUSY",
            message: `Another tab currently holds the TreeDB OPFS lock for this index. Close duplicate tabs and retry. (${msg})`
        };
    }
    if (code === "ENOSPC" || domName === "QuotaExceededError" || /quota/i.test(msg)) {
        return {
            code: "QUOTA_EXCEEDED",
            message: `Browser storage quota exceeded while caching the TreeDB index in OPFS. Free disk space or clear cached site data and retry. (${msg})`
        };
    }
    if (err?.customCode) {
        return { code: err.customCode, message: msg };
    }
    if (
        code === "ENOSYS" ||
        domName === "NotSupportedError" ||
        domName === "SecurityError" ||
        /createSyncAccessHandle is not a function|getDirectory is unavailable|Web Locks|DecompressionStream/i.test(msg)
    ) {
        return {
            code: "OPFS_UNAVAILABLE",
            message: `Origin Private File System (OPFS) synchronous access is unavailable in this browser context. Use a modern non-incognito browser over HTTPS or localhost. (${msg})`
        };
    }
    return { code: "WORKER_ERROR", message: msg };
}

function makeCodedError(customCode, message) {
    return Object.assign(new Error(message), { customCode });
}

function sleepMs(ms) {
    return new Promise(resolve => setTimeout(resolve, ms));
}

async function ensureMount(storeName) {
    const target = storeName || DEFAULT_STORE;
    if (mount) {
        if (target !== mountedStore) {
            throw makeCodedError("WORKER_ERROR", `Worker is already mounted to store "${mountedStore}", cannot switch to "${target}"`);
        }
        return mount;
    }
    // Retry briefly on transient reload races while the previous page's Worker tears down.
    let lastErr;
    for (let attempt = 0; attempt < 10; attempt++) {
        try {
            mount = await installOPFS(target);
            mountedStore = target;
            return mount;
        } catch (err) {
            lastErr = err;
            if (!isTransientLockError(err) || attempt === 9) {
                throw err;
            }
            await sleepMs(250);
        }
    }
    throw lastErr;
}

function ensureWasm() {
    if (wasmPromise) return wasmPromise;
    wasmPromise = (async () => {
        if (!mount) {
            throw makeCodedError("WORKER_ERROR", "OPFS must be mounted before initializing TreeDB WASM");
        }
        let rejectStartup;
        const ready = new Promise((resolve, reject) => {
            globalThis.treedbReady = resolve;
            rejectStartup = reject;
        });
        importScripts("./wasm/wasm_exec.js");
        const go = new Go();
        const wasmResp = await fetch("./wasm/treedb.wasm");
        if (!wasmResp.ok) {
            throw makeCodedError("NETWORK_ERROR", `Failed to fetch treedb.wasm (HTTP ${wasmResp.status})`);
        }
        let instance;
        if (typeof WebAssembly.instantiateStreaming === "function") {
            try {
                const res = await WebAssembly.instantiateStreaming(wasmResp.clone(), go.importObject);
                instance = res.instance;
            } catch (_) {
                // Fallback when server does not serve application/wasm MIME type.
                const bytes = await wasmResp.arrayBuffer();
                const res = await WebAssembly.instantiate(bytes, go.importObject);
                instance = res.instance;
            }
        } else {
            const bytes = await wasmResp.arrayBuffer();
            const res = await WebAssembly.instantiate(bytes, go.importObject);
            instance = res.instance;
        }
        const onExit = error => {
            terminalError = error;
            dbOpened = false;
            rejectStartup(error);
            rejectActive?.(error);
            closeRangeCacheHandles();
            if (mount) {
                mount.release().catch(e => console.error("TreeDB mount release:", e));
            }
        };
        go.run(instance).then(() => onExit(new Error("TreeDB Go WASM runtime exited")), onExit);
        await ready;
    })().catch(err => {
        wasmPromise = null;
        throw err;
    });
    return wasmPromise;
}

function callWasm(req) {
    if (terminalError) return Promise.reject(terminalError);
    if (typeof globalThis.treedbRequest !== "function") {
        return Promise.reject(makeCodedError("WORKER_ERROR", "TreeDB WASM runtime is not initialized"));
    }
    return new Promise((resolve, reject) => {
        rejectActive = reject;
        const accepted = globalThis.treedbRequest(req, (err, value) => {
            rejectActive = null;
            if (err === null || err === undefined) {
                resolve(value);
                return;
            }
            const msg = typeof err === "string" ? err : (err?.error || err?.message || String(err));
            reject(new Error(msg));
        });
        if (!accepted) {
            rejectActive = null;
            reject(new Error("TreeDB WASM worker queue is busy"));
        }
    });
}

// --- Zero-dependency streaming POSIX / USTAR / PAX / GNU tar.gz extractor ---

function readNullTermString(buf, start, length) {
    let end = start;
    const limit = start + length;
    while (end < limit && buf[end] !== 0) end++;
    return utf8Decoder.decode(buf.subarray(start, end));
}

function parseTarNumber(buf, start, length) {
    // Support GNU base-256 binary encoding when MSB is set.
    if (length > 0 && (buf[start] & 0x80) !== 0) {
        let val = buf[start] & 0x7f;
        for (let i = start + 1; i < start + length; i++) {
            val = val * 256 + buf[i];
        }
        return val;
    }
    const raw = readNullTermString(buf, start, length).trim();
    if (!raw) return 0;
    const parsed = parseInt(raw, 8);
    if (!Number.isFinite(parsed) || parsed < 0) {
        throw makeCodedError("ARCHIVE_ERROR", `Invalid tar octal field: "${raw}"`);
    }
    return parsed;
}

function isZeroBlock(block) {
    for (let i = 0; i < TAR_BLOCK; i++) {
        if (block[i] !== 0) return false;
    }
    return true;
}

function verifyTarChecksum(block) {
    const expected = parseTarNumber(block, 148, 8);
    let unsignedSum = 0;
    let signedSum = 0;
    for (let i = 0; i < TAR_BLOCK; i++) {
        const b = (i >= 148 && i < 156) ? 0x20 : block[i];
        unsignedSum += b;
        signedSum += b < 128 ? b : b - 256;
    }
    if (expected !== unsignedSum && expected !== signedSum) {
        throw makeCodedError("ARCHIVE_ERROR", "Corrupt tar header checksum");
    }
}

function parsePaxRecords(bytes) {
    const out = {};
    let pos = 0;
    while (pos < bytes.length) {
        let sp = pos;
        while (sp < bytes.length && bytes[sp] !== 0x20) sp++;
        if (sp >= bytes.length) break;
        const lenStr = utf8Decoder.decode(bytes.subarray(pos, sp));
        const recLen = parseInt(lenStr, 10);
        if (!Number.isSafeInteger(recLen) || recLen <= 0 || pos + recLen > bytes.length) break;
        const record = utf8Decoder.decode(bytes.subarray(sp + 1, pos + recLen - 1));
        const eq = record.indexOf("=");
        if (eq > 0) {
            out[record.slice(0, eq)] = record.slice(eq + 1);
        }
        pos += recLen;
    }
    return out;
}

function sanitizeArchivePath(rawPath) {
    if (typeof rawPath !== "string" || rawPath.includes("\0") || rawPath.includes("\\")) {
        throw makeCodedError("ARCHIVE_ERROR", `Unsafe archive path: "${rawPath}"`);
    }
    let cleaned = rawPath;
    while (cleaned.startsWith("./")) cleaned = cleaned.slice(2);
    if (cleaned.startsWith("/")) {
        throw makeCodedError("ARCHIVE_ERROR", `Absolute path rejected in archive: "${rawPath}"`);
    }
    // Strip trailing slashes for directories.
    cleaned = cleaned.replace(/\/+$/, "");
    if (!cleaned || cleaned === ".") return "";
    const segments = cleaned.split("/");
    const out = [];
    for (const seg of segments) {
        if (!seg || seg === ".") continue;
        if (seg === "..") {
            throw makeCodedError("ARCHIVE_ERROR", `Path traversal rejected in archive: "${rawPath}"`);
        }
        out.push(seg);
    }
    return out.join("/");
}

async function extractTarGzToOPFS(response, opfsMount, destRoot, onProgress) {
    if (typeof DecompressionStream !== "function") {
        throw makeCodedError("OPFS_UNAVAILABLE", "DecompressionStream('gzip') is unavailable in this browser");
    }
    if (!response.body) {
        throw makeCodedError("NETWORK_ERROR", "Response body stream is unavailable");
    }

    const totalBytes = Number(response.headers.get("content-length")) || 0;
    let loadedBytes = 0;
    let filesExtracted = 0;
    let lastProgressAt = 0;

    function emitProgress(phase, force = false) {
        const now = performance.now();
        if (!force && now - lastProgressAt < 80) return;
        lastProgressAt = now;
        onProgress({ phase, cached: false, loaded: loadedBytes, total: totalBytes, files: filesExtracted });
    }

    const meter = new TransformStream({
        transform(chunk, controller) {
            loadedBytes += chunk.byteLength;
            emitProgress(filesExtracted > 0 ? "extracting" : "downloading");
            controller.enqueue(chunk);
        }
    });

    const decompressed = response.body
        .pipeThrough(meter)
        .pipeThrough(new DecompressionStream("gzip"));
    const reader = decompressed.getReader();

    // Streaming tar state machine
    let state = "HEADER"; // HEADER | FILE_DATA | META_DATA | SKIP_DATA | PADDING
    const headerBuf = new Uint8Array(TAR_BLOCK);
    let headerFill = 0;
    let zeroBlocks = 0;

    let remaining = 0;
    let padRemaining = 0;
    let activeFD = null;

    let metaType = 0;
    let metaBuf = null;
    let metaFill = 0;
    let paxNext = null;
    let paxGlobal = {};
    let gnuLongName = null;

    async function closeActiveFD() {
        if (activeFD !== null) {
            const fd = activeFD;
            activeFD = null;
            await opfsMount.closeWrite(fd);
        }
    }

    try {
        while (true) {
            const { done, value } = await reader.read();
            if (done) break;
            if (!value || value.byteLength === 0) continue;

            let offset = 0;
            while (offset < value.byteLength) {
                if (state === "HEADER") {
                    const need = TAR_BLOCK - headerFill;
                    const take = Math.min(need, value.byteLength - offset);
                    headerBuf.set(value.subarray(offset, offset + take), headerFill);
                    headerFill += take;
                    offset += take;
                    if (headerFill < TAR_BLOCK) continue;
                    headerFill = 0;

                    if (isZeroBlock(headerBuf)) {
                        zeroBlocks++;
                        if (zeroBlocks >= 2) {
                            // End of archive marker reached; drain remaining gzip trailer cleanly.
                            state = "EOF";
                            offset = value.byteLength;
                            break;
                        }
                        continue;
                    }
                    zeroBlocks = 0;
                    verifyTarChecksum(headerBuf);

                    const magic = readNullTermString(headerBuf, 257, 6);
                    const rawName = readNullTermString(headerBuf, 0, 100);
                    const rawPrefix = magic.startsWith("ustar") ? readNullTermString(headerBuf, 345, 155) : "";
                    let entryPath = rawPrefix ? `${rawPrefix}/${rawName}` : rawName;
                    let entrySize = parseTarNumber(headerBuf, 124, 12);
                    const typeflag = headerBuf[156];

                    if (typeflag === 120 /* 'x' */ || typeflag === 103 /* 'g' */ || typeflag === 76 /* 'L' */) {
                        if (entrySize > MAX_META_BYTES) {
                            throw makeCodedError("ARCHIVE_ERROR", "Tar extended header exceeds safety limit");
                        }
                        metaType = typeflag;
                        metaBuf = new Uint8Array(entrySize);
                        metaFill = 0;
                        remaining = entrySize;
                        padRemaining = (TAR_BLOCK - (entrySize % TAR_BLOCK)) % TAR_BLOCK;
                        state = remaining > 0 ? "META_DATA" : (padRemaining > 0 ? "PADDING" : "HEADER");
                        continue;
                    }

                    // Apply PAX global, PAX next-entry, and GNU longname overrides.
                    const mergedPax = paxNext ? Object.assign({}, paxGlobal, paxNext) : paxGlobal;
                    if (mergedPax.path) entryPath = mergedPax.path;
                    if (mergedPax.size !== undefined) {
                        const paxSize = Number(mergedPax.size);
                        if (!Number.isSafeInteger(paxSize) || paxSize < 0) {
                            throw makeCodedError("ARCHIVE_ERROR", "Invalid PAX size attribute");
                        }
                        entrySize = paxSize;
                    }
                    if (gnuLongName !== null) entryPath = gnuLongName;
                    paxNext = null;
                    gnuLongName = null;

                    const pad = (TAR_BLOCK - (entrySize % TAR_BLOCK)) % TAR_BLOCK;

                    // Regular file: typeflag 0 or '0' (48)
                    if (typeflag === 0 || typeflag === 48) {
                        const cleanPath = sanitizeArchivePath(entryPath);
                        if (!cleanPath) {
                            throw makeCodedError("ARCHIVE_ERROR", "Empty file path in tar archive");
                        }
                        const targetPath = `${destRoot}/${cleanPath}`;
                        activeFD = await opfsMount.openForWrite(targetPath);
                        remaining = entrySize;
                        padRemaining = pad;
                        if (remaining === 0) {
                            await closeActiveFD();
                            filesExtracted++;
                            emitProgress("extracting");
                            state = padRemaining > 0 ? "PADDING" : "HEADER";
                        } else {
                            state = "FILE_DATA";
                        }
                        continue;
                    }

                    // Directory: typeflag '5' (53)
                    if (typeflag === 53) {
                        const cleanPath = sanitizeArchivePath(entryPath);
                        if (cleanPath) {
                            await opfsMount.mkdirp(`${destRoot}/${cleanPath}`);
                        }
                        remaining = entrySize;
                        padRemaining = pad;
                        state = remaining > 0 ? "SKIP_DATA" : (padRemaining > 0 ? "PADDING" : "HEADER");
                        continue;
                    }

                    // Ignore other entry types (e.g. symlinks) safely without writing.
                    remaining = entrySize;
                    padRemaining = pad;
                    state = remaining > 0 ? "SKIP_DATA" : (padRemaining > 0 ? "PADDING" : "HEADER");
                    continue;
                }

                if (state === "FILE_DATA") {
                    const take = Math.min(remaining, value.byteLength - offset);
                    await opfsMount.writeChunk(activeFD, value.subarray(offset, offset + take));
                    offset += take;
                    remaining -= take;
                    if (remaining === 0) {
                        await closeActiveFD();
                        filesExtracted++;
                        emitProgress("extracting");
                        state = padRemaining > 0 ? "PADDING" : "HEADER";
                    }
                    continue;
                }

                if (state === "META_DATA") {
                    const take = Math.min(remaining, value.byteLength - offset);
                    metaBuf.set(value.subarray(offset, offset + take), metaFill);
                    metaFill += take;
                    offset += take;
                    remaining -= take;
                    if (remaining === 0) {
                        if (metaType === 120 /* 'x' */) {
                            paxNext = parsePaxRecords(metaBuf);
                        } else if (metaType === 103 /* 'g' */) {
                            paxGlobal = Object.assign(paxGlobal, parsePaxRecords(metaBuf));
                        } else if (metaType === 76 /* 'L' */) {
                            gnuLongName = readNullTermString(metaBuf, 0, metaBuf.length);
                        }
                        metaBuf = null;
                        state = padRemaining > 0 ? "PADDING" : "HEADER";
                    }
                    continue;
                }

                if (state === "SKIP_DATA") {
                    const take = Math.min(remaining, value.byteLength - offset);
                    offset += take;
                    remaining -= take;
                    if (remaining === 0) {
                        state = padRemaining > 0 ? "PADDING" : "HEADER";
                    }
                    continue;
                }

                if (state === "PADDING") {
                    const take = Math.min(padRemaining, value.byteLength - offset);
                    offset += take;
                    padRemaining -= take;
                    if (padRemaining === 0) {
                        state = "HEADER";
                    }
                    continue;
                }

                if (state === "EOF") {
                    offset = value.byteLength;
                    break;
                }
            }
        }

        if (state === "FILE_DATA" || state === "META_DATA" || state === "SKIP_DATA" || headerFill > 0) {
            throw makeCodedError("ARCHIVE_ERROR", "Truncated tar.gz archive");
        }
        if (filesExtracted === 0) {
            throw makeCodedError("ARCHIVE_ERROR", "Index archive contained no files");
        }
        emitProgress("extracting", true);
        return { filesExtracted, loadedBytes, totalBytes };
    } catch (err) {
        await closeActiveFD().catch(() => {});
        throw err;
    } finally {
        reader.releaseLock();
    }
}

// --- OPFS 128 KiB Block Cache & Lazy HTTP 206 Range Bridge ---

function segmentSlug(segPath, sha256) {
    const base = String(segPath || "seg")
        .replace(/[^a-zA-Z0-9_-]+/g, "_")
        .replace(/^_+|_+$/g, "")
        .slice(-96) || "seg";
    const hash = String(sha256 || "nosha")
        .replace(/[^a-zA-Z0-9]/g, "")
        .slice(0, 8) || "nosha";
    return `${base}-${hash}`;
}

function isBitSet(bitmap, idx) {
    return (bitmap[idx >> 3] & (1 << (idx & 7))) !== 0;
}

function setBit(bitmap, idx) {
    bitmap[idx >> 3] |= (1 << (idx & 7));
}

function clearBit(bitmap, idx) {
    bitmap[idx >> 3] &= ~(1 << (idx & 7));
}

function blockByteLength(seg, blockIdx) {
    const start = blockIdx * rangeBlockSize;
    if (start >= seg.size) return 0;
    return Math.min(rangeBlockSize, seg.size - start);
}

function countCachedBlocksAndBytes(seg) {
    let cachedBlocks = 0;
    let cachedBytes = 0;
    for (let b = 0; b < seg.blocks; b++) {
        if (isBitSet(seg.bitmap, b)) {
            cachedBlocks++;
            cachedBytes += blockByteLength(seg, b);
        }
    }
    return { cachedBlocks, cachedBytes };
}

function syncWriteFull(handle, bytes, at) {
    let done = 0;
    while (done < bytes.length) {
        const n = handle.write(bytes.subarray(done), { at: at + done });
        if (!Number.isSafeInteger(n) || n <= 0) {
            throw makeCodedError("WORKER_ERROR", "Short OPFS block cache write");
        }
        done += n;
    }
}

function syncReadFull(handle, bytes, at) {
    let done = 0;
    while (done < bytes.length) {
        const n = handle.read(bytes.subarray(done), { at: at + done });
        if (!Number.isSafeInteger(n) || n <= 0) {
            throw makeCodedError("WORKER_ERROR", "Short OPFS block cache read");
        }
        done += n;
    }
}

function recordRecentBlock(seg, blockIdx, now) {
    seg.lastAccess[blockIdx] = now;
    seg.recentRing.push({ block: blockIdx, ts: now });
    if (seg.recentRing.length > RECENT_RING_MAX) {
        seg.recentRing.splice(0, seg.recentRing.length - RECENT_RING_MAX);
    }
    let set = queryTelemetry.recentBySeg.get(seg.path);
    if (!set) {
        set = new Set();
        queryTelemetry.recentBySeg.set(seg.path, set);
    }
    set.add(blockIdx);
}

function getRecentBlocks(seg, now) {
    const out = new Set();
    // Include blocks touched in the last RECENT_WINDOW_MS from the ring buffer
    const cutoff = now - RECENT_WINDOW_MS;
    let keepFrom = 0;
    for (let i = 0; i < seg.recentRing.length; i++) {
        const entry = seg.recentRing[i];
        if (entry.ts < cutoff) {
            keepFrom = i + 1;
        } else if (isBitSet(seg.bitmap, entry.block)) {
            out.add(entry.block);
        }
    }
    if (keepFrom > 0) {
        seg.recentRing.splice(0, keepFrom);
    }
    // Also include blocks touched in the latest query
    const qSet = queryTelemetry.recentBySeg.get(seg.path);
    if (qSet) {
        for (const b of qSet) {
            if (isBitSet(seg.bitmap, b)) out.add(b);
        }
    }
    return Array.from(out);
}

function buildCacheStatus() {
    const now = Date.now();
    let totalSegmentBytes = 0;
    let cachedSegmentBytes = 0;
    const segments = rangeSegments.map(seg => {
        const { cachedBlocks, cachedBytes } = countCachedBlocksAndBytes(seg);
        totalSegmentBytes += seg.size;
        cachedSegmentBytes += cachedBytes;
        return {
            path: seg.path,
            url: seg.url,
            size: seg.size,
            blocks: seg.blocks,
            cachedBlocks,
            cachedBytes,
            bitmap: Array.from(seg.bitmap),
            recentBlocks: getRecentBlocks(seg, now)
        };
    });
    return {
        mode: cacheMode,
        blockSize: rangeBlockSize,
        indexBytes: cachedIndexBytes,
        indexDbBytes: cachedIndexDbBytes,
        totalSegmentBytes,
        cachedSegmentBytes,
        hits: rangeStats.hits,
        misses: rangeStats.misses,
        netBytes: rangeStats.netBytes,
        segments
    };
}

function pushCacheStatus(immediate = false) {
    if (immediate) {
        if (statusPushTimer) {
            clearTimeout(statusPushTimer);
            statusPushTimer = null;
        }
        lastStatusPushAt = performance.now();
        postMessage({ type: "cache_status", status: buildCacheStatus() });
        return;
    }
    const now = performance.now();
    if (now - lastStatusPushAt >= STATUS_PUSH_INTERVAL_MS) {
        lastStatusPushAt = now;
        postMessage({ type: "cache_status", status: buildCacheStatus() });
        return;
    }
    if (!statusPushTimer) {
        const delay = Math.max(20, STATUS_PUSH_INTERVAL_MS - (now - lastStatusPushAt));
        statusPushTimer = setTimeout(() => {
            statusPushTimer = null;
            lastStatusPushAt = performance.now();
            postMessage({ type: "cache_status", status: buildCacheStatus() });
        }, delay);
    }
}

function closeRangeCacheHandles() {
    for (const seg of rangeSegments) {
        try { seg.cacheHandle?.close(); } catch (_) {}
        try { seg.bitsHandle?.close(); } catch (_) {}
        seg.cacheHandle = null;
        seg.bitsHandle = null;
    }
    rangeSegments = [];
    rangeSegmentByPath.clear();
    inFlightBlocks.clear();
}

async function ensureRangeCacheDir() {
    if (rangeCacheDirHandle) return rangeCacheDirHandle;
    if (!navigator.storage?.getDirectory) {
        throw makeCodedError("OPFS_UNAVAILABLE", "OPFS getDirectory is unavailable in this browser context");
    }
    const root = await navigator.storage.getDirectory();
    rangeCacheDirHandle = await root.getDirectoryHandle(RANGE_CACHE_DIR, { create: true });
    return rangeCacheDirHandle;
}

async function clearRangeCacheDirectory() {
    closeRangeCacheHandles();
    try {
        const dir = await ensureRangeCacheDir();
        const names = [];
        for await (const [name] of dir.entries()) {
            names.push(name);
        }
        for (const name of names) {
            await dir.removeEntry(name, { recursive: true }).catch(() => {});
        }
    } catch (_) {
        // Best-effort cleanup if OPFS unavailable.
    }
    rangeStats = { hits: 0, misses: 0, netBytes: 0 };
    queryTelemetry = { hits: 0, misses: 0, netBytes: 0, recentBySeg: new Map() };
}

async function initRangeCache(remoteSegments, blockSize, pruneStale) {
    closeRangeCacheHandles();
    rangeBlockSize = Number(blockSize) > 0 ? Number(blockSize) : DEFAULT_BLOCK_SIZE;
    const dir = await ensureRangeCacheDir();

    const validFiles = new Set();
    const prepared = [];

    for (const raw of remoteSegments) {
        const segPath = String(raw.path || "");
        const sha256 = String(raw.sha256 || "");
        const segUrl = appendVersionParam(String(raw.url || ""), sha256);
        const size = Number(raw.size) || 0;
        const blocks = Number(raw.blocks) > 0 ? Number(raw.blocks) : Math.ceil(size / rangeBlockSize);
        const slug = segmentSlug(segPath, sha256);
        const cacheName = `${slug}.cache`;
        const bitsName = `${slug}.bits`;
        validFiles.add(cacheName);
        validFiles.add(bitsName);
        prepared.push({ path: segPath, url: segUrl, size, blocks, sha256, slug, cacheName, bitsName });
    }

    if (pruneStale) {
        const staleNames = [];
        for await (const [name] of dir.entries()) {
            if (!validFiles.has(name)) staleNames.push(name);
        }
        for (const name of staleNames) {
            await dir.removeEntry(name, { recursive: true }).catch(() => {});
        }
    }

    for (const item of prepared) {
        const cacheFile = await dir.getFileHandle(item.cacheName, { create: true });
        const bitsFile = await dir.getFileHandle(item.bitsName, { create: true });
        if (typeof cacheFile.createSyncAccessHandle !== "function") {
            throw makeCodedError("OPFS_UNAVAILABLE", "OPFS createSyncAccessHandle is unavailable");
        }
        const openSyncRetry = async fh => {
            let last;
            for (let attempt = 0; attempt < 8; attempt++) {
                try {
                    return await fh.createSyncAccessHandle();
                } catch (err) {
                    last = err;
                    if (!isTransientLockError(err) || attempt === 7) throw err;
                    await sleepMs(200);
                }
            }
            throw last;
        };
        const cacheHandle = await openSyncRetry(cacheFile);
        let bitsHandle;
        try {
            bitsHandle = await openSyncRetry(bitsFile);
        } catch (err) {
            try { cacheHandle.close(); } catch (_) {}
            throw err;
        }

        const bitmapBytes = Math.ceil(item.blocks / 8);
        const bitmap = new Uint8Array(bitmapBytes);
        const existingBitsSize = bitsHandle.getSize();
        const existingCacheSize = cacheHandle.getSize();

        if (existingBitsSize === bitmapBytes && bitmapBytes > 0 && existingCacheSize > 0) {
            syncReadFull(bitsHandle, bitmap, 0);
        } else {
            bitmap.fill(0);
            bitsHandle.truncate(bitmapBytes);
            if (bitmapBytes > 0) {
                syncWriteFull(bitsHandle, bitmap, 0);
            }
            bitsHandle.flush();
            if (existingCacheSize > 0) {
                cacheHandle.truncate(0);
                cacheHandle.flush();
            }
        }

        const seg = {
            path: item.path,
            url: item.url,
            size: item.size,
            blocks: item.blocks,
            sha256: item.sha256,
            slug: item.slug,
            cacheHandle,
            bitsHandle,
            bitmap,
            lastAccess: new Float64Array(item.blocks),
            recentRing: [],
            generation: 1,
            etag: null
        };
        rangeSegments.push(seg);
        rangeSegmentByPath.set(seg.path, seg);
    }
}

function findRemoteSegment(segPath) {
    if (!segPath) return null;
    const direct = rangeSegmentByPath.get(segPath);
    if (direct) return direct;
    const normalized = String(segPath).replace(/^\/db\//, "").replace(/^\.\//, "").replace(/^\/+/, "");
    const byNorm = rangeSegmentByPath.get(normalized);
    if (byNorm) return byNorm;
    for (const seg of rangeSegments) {
        if (seg.path.endsWith("/" + normalized) || normalized.endsWith("/" + seg.path)) {
            return seg;
        }
    }
    return null;
}

async function readOrFetchBlock(seg, blockIdx) {
    const blockOffset = blockIdx * rangeBlockSize;
    const expectedLen = blockByteLength(seg, blockIdx);
    if (expectedLen <= 0) return new Uint8Array(0);

    if (isBitSet(seg.bitmap, blockIdx)) {
        const t0 = performance.now();
        const buf = new Uint8Array(expectedLen);
        syncReadFull(seg.cacheHandle, buf, blockOffset);
        const ms = performance.now() - t0;
        const now = Date.now();
        rangeStats.hits++;
        queryTelemetry.hits++;
        recordRecentBlock(seg, blockIdx, now);
        postMessage({
            type: "range_event",
            ts: now,
            seg: seg.path,
            block: blockIdx,
            offset: blockOffset,
            bytes: expectedLen,
            hit: true,
            ms
        });
        pushCacheStatus(false);
        return buf;
    }

    const inflightKey = `${seg.slug}:${blockIdx}`;
    const existing = inFlightBlocks.get(inflightKey);
    if (existing) {
        return existing;
    }

    const genAtStart = seg.generation;
    const promise = (async () => {
        const t0 = performance.now();
        const start = blockOffset;
        const end = blockOffset + expectedLen - 1;
        const resp = await fetch(seg.url, {
            headers: { Range: `bytes=${start}-${end}` }
        });
        const respEtag = resp.headers.get("ETag") || resp.headers.get("Last-Modified") || null;
        if (resp.status === 416 || resp.status === 404) {
            throw makeCodedError("STALE_INDEX", `HTTP ${resp.status} fetching range bytes=${start}-${end} of ${seg.path} (remote index updated)`);
        }
        let blockData;
        if (resp.status === 206) {
            const cr = resp.headers.get("Content-Range") || "";
            const totalMatch = /\/(\d+)\s*$/.exec(cr);
            if (totalMatch && seg.size > 0) {
                const remoteTotal = Number(totalMatch[1]);
                if (Number.isFinite(remoteTotal) && remoteTotal !== seg.size) {
                    throw makeCodedError("STALE_INDEX", `Remote segment ${seg.path} size changed (${remoteTotal} != ${seg.size})`);
                }
            }
            if (respEtag) {
                if (seg.etag && seg.etag !== respEtag) {
                    throw makeCodedError("STALE_INDEX", `Remote segment ${seg.path} ETag changed mid-session`);
                }
                seg.etag = respEtag;
            }
            const arr = new Uint8Array(await resp.arrayBuffer());
            if (arr.byteLength < expectedLen) {
                throw makeCodedError("STALE_INDEX", `Short HTTP 206 read for ${seg.path} block #${blockIdx} (${arr.byteLength}/${expectedLen} B)`);
            }
            blockData = arr.byteLength === expectedLen ? arr : arr.subarray(0, expectedLen);
        } else if (resp.status === 200) {
            const full = new Uint8Array(await resp.arrayBuffer());
            if (seg.size > 0 && full.byteLength !== seg.size) {
                throw makeCodedError("STALE_INDEX", `Remote segment ${seg.path} size changed (${full.byteLength} != ${seg.size})`);
            }
            if (full.byteLength < start + expectedLen) {
                throw makeCodedError("STALE_INDEX", `Short HTTP 200 read for ${seg.path} block #${blockIdx}`);
            }
            blockData = full.subarray(start, start + expectedLen);
        } else {
            throw makeCodedError("NETWORK_ERROR", `HTTP ${resp.status} fetching range bytes=${start}-${end} of ${seg.path}`);
        }

        const now = Date.now();
        if (seg.generation === genAtStart && seg.cacheHandle && seg.bitsHandle) {
            syncWriteFull(seg.cacheHandle, blockData, blockOffset);
            seg.cacheHandle.flush();
            setBit(seg.bitmap, blockIdx);
            const byteIdx = blockIdx >> 3;
            syncWriteFull(seg.bitsHandle, seg.bitmap.subarray(byteIdx, byteIdx + 1), byteIdx);
            seg.bitsHandle.flush();
            recordRecentBlock(seg, blockIdx, now);
        }

        const ms = performance.now() - t0;
        rangeStats.misses++;
        rangeStats.netBytes += expectedLen;
        queryTelemetry.misses++;
        queryTelemetry.netBytes += expectedLen;
        postMessage({
            type: "range_event",
            ts: now,
            seg: seg.path,
            block: blockIdx,
            offset: blockOffset,
            bytes: expectedLen,
            hit: false,
            ms
        });
        pushCacheStatus(false);
        return blockData;
    })().finally(() => {
        inFlightBlocks.delete(inflightKey);
    });

    inFlightBlocks.set(inflightKey, promise);
    return promise;
}

function readRemoteRange(segPath, offset, length, callback) {
    (async () => {
        const seg = findRemoteSegment(segPath);
        if (!seg) {
            throw makeCodedError("WORKER_ERROR", `Unknown remote segment: ${segPath}`);
        }
        const off = Number(offset);
        const len = Number(length);
        if (!Number.isSafeInteger(off) || !Number.isSafeInteger(len) || off < 0 || len < 0) {
            throw makeCodedError("WORKER_ERROR", `Invalid remote range (${offset}, ${length}) for ${segPath}`);
        }
        if (len === 0) {
            return new Uint8Array(0);
        }
        if (off >= seg.size) {
            return new Uint8Array(0);
        }
        const effectiveLen = Math.min(len, seg.size - off);
        const firstBlock = Math.floor(off / rangeBlockSize);
        const lastBlock = Math.floor((off + effectiveLen - 1) / rangeBlockSize);

        const tasks = [];
        for (let b = firstBlock; b <= lastBlock; b++) {
            tasks.push(readOrFetchBlock(seg, b));
        }
        const blocks = await Promise.all(tasks);

        const out = new Uint8Array(effectiveLen);
        for (let i = 0; i < blocks.length; i++) {
            const b = firstBlock + i;
            const blockBuf = blocks[i];
            const bStart = b * rangeBlockSize;
            const sliceStart = Math.max(0, off - bStart);
            const sliceEnd = Math.min(blockBuf.byteLength, off + effectiveLen - bStart);
            if (sliceEnd <= sliceStart) continue;
            const dstOffset = Math.max(0, bStart - off);
            out.set(blockBuf.subarray(sliceStart, sliceEnd), dstOffset);
        }
        return out;
    })().then(
        bytes => callback(null, bytes),
        err => callback(err?.message || String(err), null)
    );
}

// --- RPC Handlers ---

async function refreshIndexStats(opfsMount) {
    try {
        const st = await opfsMount.dirStats(DB_DIR);
        cachedIndexBytes = st.totalBytes || 0;
        cachedIndexDbBytes = st.indexDbBytes || st.totalBytes || 0;
    } catch (_) {
        cachedIndexBytes = 0;
        cachedIndexDbBytes = 0;
    }
}

async function handleHydrate(req) {
    const store = req.store || DEFAULT_STORE;
    const force = !!req.force;
    const forceFullPack = !!req.forceFullPack;
    const remoteSegments = Array.isArray(req.remoteSegments) ? req.remoteSegments : [];
    const metaUrl = typeof req.metaUrl === "string" ? req.metaUrl.trim() : "";
    const metaSha256 = typeof req.metaSha256 === "string" ? req.metaSha256.trim() : "";
    const blockSize = Number(req.blockSize) > 0 ? Number(req.blockSize) : DEFAULT_BLOCK_SIZE;
    const manifestUrl = typeof req.manifestUrl === "string" && req.manifestUrl.trim()
        ? req.manifestUrl.trim()
        : (lastHydrateContext?.manifestUrl || new URL("./release/manifest.json", self.location.href).href);

    lastHydrateContext = {
        store,
        manifestUrl,
        metaSha256,
        packSha256: typeof req.sha256 === "string" ? req.sha256.trim() : "",
        forceFullPack
    };

    const opfsMount = await ensureMount(store);

    // Preferred path: Index-Local, Log-Remote lazy HTTP Range hydration
    if (!forceFullPack && metaUrl && remoteSegments.length > 0) {
        cacheMode = "lazy-range";
        const existingMetaSha = await opfsMount.readMarker(META_MARKER_PATH);
        const metaHit = !force && metaSha256 && existingMetaSha && existingMetaSha.trim() === metaSha256;

        if (!metaHit) {
            if (dbOpened) {
                await callWasm({ op: "close" }).catch(() => {});
                dbOpened = false;
            }
            await opfsMount.removePath(META_MARKER_PATH);
            await opfsMount.removePath(MARKER_PATH);
            await opfsMount.resetDir(DB_DIR);

            postMessage({ type: "progress", phase: "downloading", mode: "lazy-range", cached: false, loaded: 0, total: Number(req.metaBytes) || 0, files: 0 });
            let fetchMetaUrl = appendVersionParam(metaUrl, metaSha256);
            if (req._retriedOpen) {
                fetchMetaUrl += (fetchMetaUrl.includes("?") ? "&" : "?") + "t=" + Date.now();
            }
            const response = await fetch(fetchMetaUrl, { cache: "no-store" });
            if (!response.ok) {
                throw makeCodedError("NETWORK_ERROR", `Failed to download index metadata pack (HTTP ${response.status})`);
            }
            await extractTarGzToOPFS(response, opfsMount, DB_DIR, progress => {
                postMessage({ type: "progress", mode: "lazy-range", ...progress });
            });
        }

        // Open sync access handles for all remote segments, preserving cached blocks on reload
        // and pruning any stale segment cache files whose sha256 no longer matches.
        await initRangeCache(remoteSegments, blockSize, true);
        globalThis.treedbReadRemoteRange = readRemoteRange;
        await refreshIndexStats(opfsMount);

        postMessage({ type: "progress", phase: "opening", mode: "lazy-range", cached: metaHit, loaded: 0, total: 0, files: 0 });
        await ensureWasm();
        if (dbOpened) {
            await callWasm({ op: "close" }).catch(() => {});
            dbOpened = false;
        }
        let openRes;
        try {
            openRes = await callWasm({
                op: "open",
                dir: DB_DIR,
                remoteSegments: remoteSegments.map(s => ({ path: s.path, size: Number(s.size) || 0 }))
            });
        } catch (openErr) {
            // Never leave a mismatched or stale index.db marked valid in OPFS.
            await opfsMount.removePath(META_MARKER_PATH).catch(() => {});
            await opfsMount.removePath(MARKER_PATH).catch(() => {});
            await opfsMount.resetDir(DB_DIR).catch(() => {});
            if (!req._retriedOpen) {
                return handleHydrate(Object.assign({}, req, { force: true, _retriedOpen: true }));
            }
            throw openErr;
        }
        if (!metaHit && metaSha256) {
            await opfsMount.writeMarker(META_MARKER_PATH, metaSha256);
        }
        dbOpened = true;
        const cacheStatus = buildCacheStatus();
        postMessage({ type: "cache_status", status: cacheStatus });
        return {
            cached: metaHit,
            mode: "lazy-range",
            manifest: openRes?.manifest || openRes,
            cacheStatus
        };
    }

    // Legacy / full-pack fallback hydration
    cacheMode = "full-pack";
    closeRangeCacheHandles();
    delete globalThis.treedbReadRemoteRange;

    const packUrl = req.packUrl;
    const sha256 = typeof req.sha256 === "string" ? req.sha256.trim() : "";
    const existingSha = await opfsMount.readMarker(MARKER_PATH);

    if (!force && sha256 && existingSha && existingSha.trim() === sha256) {
        await refreshIndexStats(opfsMount);
        postMessage({ type: "progress", phase: "opening", mode: "full-pack", cached: true, loaded: 0, total: 0, files: 0 });
        await ensureWasm();
        if (dbOpened) {
            await callWasm({ op: "close" }).catch(() => {});
            dbOpened = false;
        }
        const openRes = await callWasm({ op: "open", dir: DB_DIR });
        dbOpened = true;
        const cacheStatus = buildCacheStatus();
        postMessage({ type: "cache_status", status: cacheStatus });
        return { cached: true, mode: "full-pack", manifest: openRes?.manifest || openRes, cacheStatus };
    }

    if (!packUrl) {
        throw makeCodedError("WORKER_ERROR", "Missing packUrl for hydrate");
    }

    if (dbOpened) {
        await callWasm({ op: "close" }).catch(() => {});
        dbOpened = false;
    }

    // Remove markers first so an interrupted extraction never looks valid on reload.
    await opfsMount.removePath(MARKER_PATH);
    await opfsMount.removePath(META_MARKER_PATH);
    await opfsMount.resetDir(DB_DIR);

    postMessage({ type: "progress", phase: "downloading", mode: "full-pack", cached: false, loaded: 0, total: 0, files: 0 });
    const response = await fetch(packUrl);
    if (!response.ok) {
        throw makeCodedError("NETWORK_ERROR", `Failed to download index pack (HTTP ${response.status})`);
    }

    const extractStats = await extractTarGzToOPFS(response, opfsMount, DB_DIR, progress => {
        postMessage({ type: "progress", mode: "full-pack", ...progress });
    });

    if (sha256) {
        await opfsMount.writeMarker(MARKER_PATH, sha256);
    }

    await refreshIndexStats(opfsMount);

    postMessage({
        type: "progress",
        phase: "opening",
        mode: "full-pack",
        cached: false,
        loaded: extractStats.loadedBytes,
        total: extractStats.totalBytes,
        files: extractStats.filesExtracted
    });

    await ensureWasm();
    const openRes = await callWasm({ op: "open", dir: DB_DIR });
    dbOpened = true;
    const cacheStatus = buildCacheStatus();
    postMessage({ type: "cache_status", status: cacheStatus });
    return {
        cached: false,
        mode: "full-pack",
        manifest: openRes?.manifest || openRes,
        filesExtracted: extractStats.filesExtracted,
        cacheStatus
    };
}

function evictSingleSegment(seg) {
    seg.generation++;
    seg.bitmap.fill(0);
    if (seg.bitsHandle) {
        if (seg.bitmap.length > 0) {
            syncWriteFull(seg.bitsHandle, seg.bitmap, 0);
        }
        seg.bitsHandle.flush();
    }
    if (seg.cacheHandle) {
        seg.cacheHandle.truncate(0);
        seg.cacheHandle.flush();
    }
    seg.lastAccess.fill(0);
    seg.recentRing.length = 0;
    queryTelemetry.recentBySeg.delete(seg.path);
}

async function handleEvictSegment(req) {
    const seg = findRemoteSegment(req.path);
    if (!seg) {
        throw makeCodedError("WORKER_ERROR", `Segment not found: ${req.path}`);
    }
    evictSingleSegment(seg);
    const status = buildCacheStatus();
    postMessage({ type: "cache_status", status });
    return status;
}

async function handleEvictColdest(req) {
    const rawFrac = typeof req.fraction === "number" ? req.fraction : 0.5;
    const fraction = Math.max(0.01, Math.min(1, rawFrac));

    const cachedEntries = [];
    for (let sIdx = 0; sIdx < rangeSegments.length; sIdx++) {
        const seg = rangeSegments[sIdx];
        for (let b = 0; b < seg.blocks; b++) {
            if (isBitSet(seg.bitmap, b)) {
                cachedEntries.push({ seg, sIdx, block: b, ts: seg.lastAccess[b] || 0 });
            }
        }
    }

    if (cachedEntries.length > 0) {
        cachedEntries.sort((a, b) => (a.ts - b.ts) || (a.sIdx - b.sIdx) || (a.block - b.block));
        const evictCount = Math.max(1, Math.ceil(cachedEntries.length * fraction));
        const dirtySegs = new Set();

        for (let i = 0; i < evictCount && i < cachedEntries.length; i++) {
            const { seg, block } = cachedEntries[i];
            clearBit(seg.bitmap, block);
            seg.lastAccess[block] = 0;
            const qSet = queryTelemetry.recentBySeg.get(seg.path);
            if (qSet) qSet.delete(block);
            dirtySegs.add(seg);
        }

        for (const seg of dirtySegs) {
            seg.generation++;
            if (seg.bitsHandle && seg.bitmap.length > 0) {
                syncWriteFull(seg.bitsHandle, seg.bitmap, 0);
                seg.bitsHandle.flush();
            }
            const { cachedBlocks } = countCachedBlocksAndBytes(seg);
            if (cachedBlocks === 0 && seg.cacheHandle) {
                seg.cacheHandle.truncate(0);
                seg.cacheHandle.flush();
            }
        }
    }

    const status = buildCacheStatus();
    postMessage({ type: "cache_status", status });
    return status;
}

async function handleClearValueLogCache() {
    for (const seg of rangeSegments) {
        evictSingleSegment(seg);
    }
    const status = buildCacheStatus();
    postMessage({ type: "cache_status", status });
    return status;
}

async function handleClearCache(req) {
    if (dbOpened) {
        await callWasm({ op: "close" }).catch(() => {});
        dbOpened = false;
    }
    const opfsMount = await ensureMount(req.store || DEFAULT_STORE);
    await opfsMount.removePath(MARKER_PATH);
    await opfsMount.removePath(META_MARKER_PATH);
    await opfsMount.resetDir(DB_DIR);
    await clearRangeCacheDirectory();
    cachedIndexBytes = 0;
    cachedIndexDbBytes = 0;
    return { ok: true };
}

self.onmessage = e => {
    if (!e.data || typeof e.data !== "object") return;
    const { id, ...req } = e.data;
    chain = chain.then(async () => {
        try {
            let value;
            switch (req.op) {
                case "hydrate":
                    value = await handleHydrate(req);
                    break;
                case "cacheStatus":
                    value = buildCacheStatus();
                    break;
                case "evictSegment":
                    value = await handleEvictSegment(req);
                    break;
                case "evictColdest":
                    value = await handleEvictColdest(req);
                    break;
                case "clearValueLogCache":
                    value = await handleClearValueLogCache();
                    break;
                case "clearCache":
                    value = await handleClearCache(req);
                    break;
                case "stats":
                    if (!dbOpened) {
                        throw makeCodedError("WORKER_ERROR", "TreeDB database is not open");
                    }
                    try {
                        value = await callWasm(req);
                    } catch (err) {
                        if (isLikelyStaleIndexError(err) && await autoRehydrateFromManifest(err.message)) {
                            value = await callWasm(req);
                        } else {
                            throw err;
                        }
                    }
                    break;
                case "search":
                case "module":
                case "atlas":
                case "areaDetail":
                case "paper":
                case "authors":
                case "authorDetail":
                case "randomMega": {
                    if (!dbOpened) {
                        throw makeCodedError("WORKER_ERROR", "TreeDB database is not open");
                    }
                    queryTelemetry = { hits: 0, misses: 0, netBytes: 0, recentBySeg: new Map() };
                    const wasmReq = (req.op === "paper" && req.paperId)
                        ? Object.assign({}, req, { id: req.paperId })
                        : req;
                    let res;
                    try {
                        res = await callWasm(wasmReq);
                    } catch (err) {
                        if (isLikelyStaleIndexError(err) && await autoRehydrateFromManifest(err.message)) {
                            queryTelemetry = { hits: 0, misses: 0, netBytes: 0, recentBySeg: new Map() };
                            res = await callWasm(wasmReq);
                        } else {
                            throw err;
                        }
                    }
                    if (cacheMode === "lazy-range") {
                        const tele = {
                            hits: queryTelemetry.hits,
                            misses: queryTelemetry.misses,
                            netBytes: queryTelemetry.netBytes
                        };
                        value = (res && typeof res === "object" && !Array.isArray(res))
                            ? Object.assign({}, res, { rangeTelemetry: tele })
                            : res;
                        if (tele.hits > 0 || tele.misses > 0) {
                            pushCacheStatus(true);
                        }
                    } else {
                        value = res;
                    }
                    break;
                }
                case "close":
                    if (dbOpened) {
                        value = await callWasm({ op: "close" });
                        dbOpened = false;
                    } else {
                        value = { ok: true };
                    }
                    break;
                default:
                    throw makeCodedError("WORKER_ERROR", `Unknown worker op: "${req.op}"`);
            }
            postMessage({ id, value });
        } catch (err) {
            const info = classifyError(err);
            postMessage({ id, error: info.message, code: info.code });
        } finally {
            rejectActive = null;
        }
    });
};
