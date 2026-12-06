// Dedicated-worker OPFS mount for Go's js/wasm Node-style syscall bridge.
// Based directly on snissn/gomap examples/treedb_browser/opfs.js (PR #6135),
// preserving 100% compatibility with Go's syscall/js globalThis.fs and
// TreeDB/internal/browserfs, plus serialized helpers for streaming pack
// hydration, marker management, and clean directory resets.
"use strict";
globalThis.installOPFS = async function installOPFS(storeName) {
    function errno(code, message = code, domName = "") {
        return Object.assign(new Error(message), {code, domName});
    }
    function translate(error) {
        if (error && typeof error.code === "string") return error;
        const domName = error?.name || "";
        const code = {NotFoundError: "ENOENT", TypeMismatchError: "ENOTDIR",
            InvalidModificationError: "EBUSY", NoModificationAllowedError: "EBUSY",
            QuotaExceededError: "ENOSPC", NotAllowedError: "EACCES", SecurityError: "EACCES",
            NotSupportedError: "ENOSYS", AbortError: "EIO"}[domName] || "EIO";
        return errno(code, error?.message || domName || code, domName);
    }
    if (typeof storeName !== "string" || !/^[a-zA-Z0-9_-]{1,80}$/.test(storeName)) {
        throw errno("EINVAL", "invalid TreeDB OPFS store name");
    }
    if (typeof DedicatedWorkerGlobalScope === "undefined" ||
        !(globalThis instanceof DedicatedWorkerGlobalScope) ||
        !navigator.storage?.getDirectory || !navigator.locks?.request) {
        throw errno("ENOSYS", "TreeDB OPFS requires a secure dedicated worker with OPFS and Web Locks", "NotSupportedError");
    }
    if (globalThis.fs) throw errno("EBUSY", "installOPFS must precede wasm_exec.js and may run once");
    let resolveLock, rejectLock, unlock;
    const locked = new Promise((resolve, reject) => { resolveLock = resolve; rejectLock = reject; });
    const hold = new Promise(resolve => { unlock = resolve; });
    const lockTask = navigator.locks.request("gomap-treedb-opfs-v1:" + storeName, {ifAvailable: true}, lock => {
        if (!lock) {
            rejectLock(errno("EBUSY", "TreeDB OPFS store already has an owner"));
            return;
        }
        resolveLock();
        return hold;
    }).catch(rejectLock);
    await locked;

    let journal;
    try {
        const bucket = await navigator.storage.getDirectory();
        const area = await bucket.getDirectoryHandle("gomap-treedb-opfs-v1", {create: true});
        const store = await area.getDirectoryHandle(storeName, {create: true});
        const journalFile = await store.getFileHandle("namespace.v1", {create: true});
        if (typeof journalFile.createSyncAccessHandle !== "function") {
            throw errno("ENOSYS", "OPFS createSyncAccessHandle is unavailable in this browser context", "NotSupportedError");
        }
        journal = await journalFile.createSyncAccessHandle();

        const constants = Object.freeze({O_RDONLY: 0, O_WRONLY: 1, O_RDWR: 2, O_CREAT: 64,
            O_EXCL: 128, O_TRUNC: 512, O_APPEND: 1024, O_DIRECTORY: 65536});
        const {O_RDONLY, O_WRONLY, O_RDWR, O_CREAT, O_EXCL, O_TRUNC, O_APPEND, O_DIRECTORY} = constants;
        const maxJournal = 16 * 1024 * 1024, maxRecord = 64 * 1024, maxFDs = 4096;
        const encode = new TextEncoder(), decode = new TextDecoder("utf-8", {fatal: true});
        const inodes = new Map(), fds = new Map(), inodeLocks = new Map();
        let device;
        const root = {id: 1, parent: null, name: "", children: new Map(), mode: 0o700,
            refs: 0, mtime: 0, io: null, links: 1};
        inodes.set(1, root);
        let nextID = 2, nextFD = 3, cursor = 0, sealed = false, poisoned = false;
        let serial = Promise.resolve();

        function crc(bytes) {
            let c = 0xffffffff;
            for (const b of bytes) {
                c ^= b;
                for (let j = 0; j < 8; j++) c = (c >>> 1) ^ ((c & 1) ? 0xedb88320 : 0);
            }
            return (c ^ 0xffffffff) >>> 0;
        }
        function writeFull(io, bytes, at) {
            let done = 0;
            while (done < bytes.length) {
                const n = io.write(bytes.subarray(done), {at: at + done});
                if (!Number.isSafeInteger(n) || n <= 0 || n > bytes.length - done) {
                    throw errno("EIO", "short OPFS write");
                }
                done += n;
            }
            return done;
        }
        function readFull(io, bytes, at) {
            let done = 0;
            while (done < bytes.length) {
                const n = io.read(bytes.subarray(done), {at: at + done});
                if (!Number.isSafeInteger(n) || n <= 0 || n > bytes.length - done) {
                    throw errno("EIO", "short OPFS namespace journal read");
                }
                done += n;
            }
        }
        function removeEntry(parent, name, node) {
            parent.children.delete(name);
            node.links--;
            if (!node.refs && !node.links) inodes.delete(node.id);
        }
        function validName(name) {
            return typeof name === "string" && name !== "" && name !== "." && name !== ".." &&
                !name.includes("/") && !name.includes("\0") && encode.encode(name).length <= 255;
        }
        function validMode(mode) { return Number.isSafeInteger(mode) && mode >= 0 && mode <= 0o777; }
        function validTime(t) { return Number.isSafeInteger(t) && t >= 0; }
        function recordNode(id, dir) {
            const node = inodes.get(id);
            if (!node?.links || (dir && !node.children)) throw errno("EIO", "invalid namespace reference");
            return node;
        }
        function wouldLoop(node, dir) {
            while (dir) {
                if (dir === node) return true;
                dir = dir.parent;
            }
            return false;
        }
        // Apply only complete records, and validate before mutating a recovered namespace.
        function apply(r) {
            if (!Array.isArray(r)) throw errno("EIO", "invalid OPFS namespace record");
            if (r[0] === "add" && r.length === 7) {
                const [, parentID, name, id, directory, mode, date] = r;
                const parent = recordNode(parentID, true);
                if (!validName(name) || id !== nextID || (directory !== 0 && directory !== 1) ||
                    !validMode(mode) || !validTime(date) || parent.children.has(name)) {
                    throw errno("EIO", "invalid OPFS namespace creation");
                }
                const node = {id, parent, name, children: directory ? new Map() : null,
                    mode, refs: 0, mtime: date, io: null, links: 1};
                parent.children.set(name, node);
                parent.mtime = date;
                inodes.set(id, node);
                nextID++;
                return node;
            }
            if (r[0] === "remove" && r.length === 5) {
                const [, parentID, name, id, date] = r;
                const parent = recordNode(parentID, true), node = parent.children.get(name);
                if (!node || node.id !== id || node.children?.size || !validTime(date)) {
                    throw errno("EIO", "invalid OPFS namespace deletion");
                }
                removeEntry(parent, name, node);
                parent.mtime = date;
                return node;
            }
            if (r[0] === "move" && r.length === 8) {
                const [, oldID, oldName, newID, newName, id, replacedID, date] = r;
                const oldDir = recordNode(oldID, true), newDir = recordNode(newID, true);
                const node = oldDir.children.get(oldName), replaced = newDir.children.get(newName);
                if (!node || node.id !== id || wouldLoop(node, newDir) || !validName(newName) ||
                    (replaced?.id || 0) !== replacedID || replaced === node || replaced?.children?.size ||
                    (replaced && !!replaced.children !== !!node.children) || !validTime(date)) {
                    throw errno("EIO", "invalid OPFS namespace rename");
                }
                if (replaced) removeEntry(newDir, newName, replaced);
                oldDir.children.delete(oldName);
                newDir.children.set(newName, node);
                node.parent = newDir;
                node.name = newName;
                oldDir.mtime = newDir.mtime = date;
                return replaced;
            }
            if (r[0] === "link" && r.length === 5) {
                const [, parentID, name, id, date] = r;
                const dir = recordNode(parentID, true), node = recordNode(id, false);
                if (node.children || !validName(name) || dir.children.has(name) || !validTime(date)) {
                    throw errno("EIO", "invalid OPFS namespace hard link");
                }
                dir.children.set(name, node);
                node.links++;
                dir.mtime = date;
                return;
            }
            if (r[0] === "chmod" && r.length === 3) {
                const [, id, mode] = r;
                const node = recordNode(id, false);
                if (!validMode(mode)) throw errno("EIO", "invalid OPFS mode");
                node.mode = mode;
                return;
            }
            throw errno("EIO", "unknown OPFS namespace operation");
        }
        function recover() {
            const size = journal.getSize();
            if (!Number.isSafeInteger(size) || size > maxJournal) throw errno("EFBIG", "OPFS namespace journal too large");
            // The virtual device, like inode numbers, must survive Worker restart:
            // stable file identities can be recorded by the Go engine.
            const superblock = new Uint8Array(16), sv = new DataView(superblock.buffer);
            const magic = 0x4f504653, version = 1;
            if (!size) {
                device = (crypto.getRandomValues(new Uint32Array(1))[0] & 0x3fffffff) || 1;
                sv.setUint32(0, magic);
                sv.setUint32(4, version);
                sv.setUint32(8, device);
                sv.setUint32(12, crc(superblock.subarray(0, 12)));
                writeFull(journal, superblock, 0);
                journal.flush();
                cursor = superblock.length;
                return;
            }
            if (size < superblock.length) throw errno("EIO", "truncated OPFS namespace superblock");
            readFull(journal, superblock, 0);
            device = sv.getUint32(8);
            if (sv.getUint32(0) !== magic || sv.getUint32(4) !== version || !device ||
                sv.getUint32(12) !== crc(superblock.subarray(0, 12))) {
                throw errno("EIO", "invalid OPFS namespace superblock");
            }
            cursor = superblock.length;
            const header = new Uint8Array(8), hv = new DataView(header.buffer);
            while (size - cursor >= header.length) {
                readFull(journal, header, cursor);
                const length = hv.getUint32(0, true);
                if (!length || length > maxRecord || hv.getUint32(4, true) !== ((~length) >>> 0)) {
                    throw errno("EIO", "invalid OPFS journal record length");
                }
                if (size - cursor < length + 12) break;
                const data = new Uint8Array(length + 4);
                readFull(journal, data, cursor + header.length);
                const body = data.subarray(0, length);
                if (crc(body) !== new DataView(data.buffer).getUint32(length, true)) {
                    throw errno("EIO", "invalid OPFS journal record checksum");
                }
                apply(JSON.parse(decode.decode(body)));
                cursor += length + 12;
            }
            if (cursor !== size) {
                // Only a demonstrably incomplete tail can be discarded.
                journal.truncate(cursor);
                journal.flush();
            }
        }
        function append(record) {
            if (poisoned) throw errno("EIO", "TreeDB OPFS journal requires reopen");
            const payload = encode.encode(JSON.stringify(record));
            if (payload.length > maxRecord || cursor + payload.length + 12 > maxJournal) {
                throw errno("ENOSPC", "TreeDB OPFS namespace journal is full");
            }
            const data = new Uint8Array(payload.length + 12), view = new DataView(data.buffer);
            view.setUint32(0, payload.length, true);
            view.setUint32(4, (~payload.length) >>> 0, true);
            data.set(payload, 8);
            view.setUint32(payload.length + 8, crc(payload), true);
            try {
                writeFull(journal, data, cursor);
                journal.flush();
                cursor += data.length;
                return apply(record);
            } catch (error) {
                // Flush outcome may be uncertain. Further mutations could otherwise
                // make memory disagree with replay; stop this owner until reopen.
                poisoned = true;
                throw error;
            }
        }
        recover();

        function descriptor(fd) {
            const result = fds.get(fd);
            if (!result) throw errno("EBADF");
            return result;
        }
        function parts(path) {
            if (typeof path !== "string" || !path || path.includes("\0")) throw errno("EINVAL");
            return path.split("/").filter(p => p && p !== ".");
        }
        function start(list) {
            if (list[0] !== "__treedb_fd") return {dir: root, begin: 0, dup: false};
            if (!/^[1-9][0-9]*$/.test(list[1] || "")) throw errno("EBADF");
            return {dir: descriptor(Number(list[1])).node, begin: 2, dup: list.length === 2};
        }
        function walk(list, dir, begin, end) {
            for (let i = begin; i < end; i++) {
                if (!dir.children || !dir.links) throw errno("ENOTDIR");
                if (list[i] === "..") {
                    dir = dir.parent || root;
                } else {
                    dir = dir.children.get(list[i]);
                    if (!dir) throw errno("ENOENT");
                }
            }
            return dir;
        }
        function lookup(path) {
            const list = parts(path), {dir, begin} = start(list);
            return walk(list, dir, begin, list.length);
        }
        function parentFor(path) {
            const list = parts(path), {dir, begin} = start(list), name = list.at(-1);
            if (list.length <= begin || !validName(name) || (!begin && list.length === 1 && name === "__treedb_fd")) {
                throw errno("EINVAL");
            }
            const parent = walk(list, dir, begin, list.length - 1);
            if (!parent.children || !parent.links) throw errno("ENOTDIR");
            return {parent, name, node: parent.children.get(name)};
        }
        function ioName(id) { return "i-" + id; }
        async function inodeFile(node) {
            try { return await store.getFileHandle(ioName(node.id)); }
            catch (error) {
                if (error.name === "NotFoundError") throw errno("EIO", "TreeDB OPFS inode data is missing");
                throw error;
            }
        }
        async function openIO(node) {
            if (!node.io) node.io = await (await inodeFile(node)).createSyncAccessHandle();
            return node.io;
        }
        async function newFile(parent, name, mode) {
            const file = await store.getFileHandle(ioName(nextID), {create: true});
            const io = await file.createSyncAccessHandle();
            try {
                // The same id may belong to an orphan from a cut before append.
                // A creation always starts empty and the journal never races it.
                io.truncate(0);
                io.flush();
                const node = append(["add", parent.id, name, nextID, 0, mode, Date.now()]);
                node.io = io;
                return node;
            } catch (error) {
                io.close();
                throw error;
            }
        }
        async function retire(node) {
            if (node.refs || node.children) return;
            if (node.io) {
                node.io.close();
                node.io = null;
            }
            if (!node.links) {
                inodes.delete(node.id);
                // Logical unlink has already committed. Physical orphan cleanup
                // failing must not report that the earlier unlink didn't occur.
                try { await store.removeEntry(ioName(node.id)); }
                catch (error) { if (error.name !== "NotFoundError") console.warn("TreeDB OPFS orphan cleanup", error); }
            }
        }
        async function stat(node) {
            let size = 0, mtime = node.mtime;
            if (!node.children) {
                if (node.io) size = node.io.getSize();
                else {
                    const info = await (await inodeFile(node)).getFile();
                    size = info.size;
                    mtime = info.lastModified;
                }
            }
            return {dev: device, ino: node.id, mode: (node.children ? 0o040000 : 0o100000) | node.mode,
                nlink: node.links, uid: 0, gid: 0, rdev: 0, size, blksize: 4096,
                blocks: Math.ceil(size / 512), atimeMs: mtime, mtimeMs: mtime, ctimeMs: mtime,
                isDirectory: () => !!node.children};
        }
        async function open(path, flags, mode) {
            if (fds.size >= maxFDs) throw errno("EMFILE");
            if (!Number.isSafeInteger(flags) || flags < 0 ||
                (flags & ~(3 | O_CREAT | O_EXCL | O_TRUNC | O_APPEND | O_DIRECTORY)) || (flags & 3) === 3) {
                throw errno("EINVAL");
            }
            const list = parts(path), {dir, begin, dup} = start(list);
            let node, read = (flags & 3) !== O_WRONLY, write = !!(flags & (O_RDWR | O_WRONLY));
            let appendMode = !!(flags & O_APPEND);
            if (dup) {
                if (flags & (O_CREAT | O_EXCL | O_TRUNC | O_APPEND)) throw errno("EINVAL");
                const from = descriptor(Number(list[1]));
                ({node, read, write, append: appendMode} = from);
            } else if (list.length === begin || list.at(-1) === "..") {
                node = walk(list, dir, begin, list.length);
            } else {
                const dest = parentFor(path);
                node = dest.node;
                if (!node && (flags & O_CREAT)) {
                    if (flags & O_DIRECTORY) throw errno("EINVAL");
                    node = await newFile(dest.parent, dest.name, mode & 0o777);
                } else if (node && (flags & (O_CREAT | O_EXCL)) === (O_CREAT | O_EXCL)) {
                    throw errno("EEXIST");
                }
            }
            if (!node) throw errno("ENOENT");
            if (node.children && (write || (flags & O_TRUNC))) throw errno("EISDIR");
            if (!node.children && (flags & O_DIRECTORY)) throw errno("ENOTDIR");
            if ((flags & O_TRUNC) && !write) throw errno("EACCES");
            if (!node.children) {
                const io = await openIO(node);
                if (flags & O_TRUNC) io.truncate(0);
            }
            const fd = nextFD++;
            if (nextFD > 0x7fffffff) nextFD = 3;
            if (fds.has(fd)) throw errno("EMFILE");
            node.refs++;
            fds.set(fd, {node, read, write, append: appendMode, position: 0});
            return fd;
        }
        async function close(fd) {
            const {node} = descriptor(fd);
            fds.delete(fd);
            if (inodeLocks.get(node.id) === fd) inodeLocks.delete(node.id);
            node.refs--;
            await retire(node);
        }
        function bufRange(buffer, offset, length) {
            if (!(buffer instanceof Uint8Array) || !Number.isSafeInteger(offset) ||
                !Number.isSafeInteger(length) || offset < 0 || length < 0 ||
                offset + length > buffer.length) throw errno("EINVAL");
            return buffer.subarray(offset, offset + length);
        }
        function positionOnly(pos) {
            if (!Number.isSafeInteger(pos) || pos < 0) throw errno("EINVAL");
            return pos;
        }
        function fdOperation(fd, write) {
            const entry = descriptor(fd);
            if (entry.node.children) throw errno("EISDIR");
            if (!(write ? entry.write : entry.read)) throw errno("EBADF");
            return entry;
        }
        async function unlink(path, directory) {
            const {parent, name, node} = parentFor(path);
            if (!node) throw errno("ENOENT");
            if (directory && !node.children) throw errno("ENOTDIR");
            if (!directory && node.children) throw errno("EISDIR");
            if (node.children?.size) throw errno("ENOTEMPTY");
            append(["remove", parent.id, name, node.id, Date.now()]);
            await retire(node);
        }
        async function rename(from, to) {
            const src = parentFor(from), dst = parentFor(to);
            if (!src.node) throw errno("ENOENT");
            if (src.node === dst.node) return;
            if (wouldLoop(src.node, dst.parent)) throw errno("EINVAL");
            if (dst.node?.children?.size) throw errno("ENOTEMPTY");
            if (dst.node && !!dst.node.children !== !!src.node.children) {
                throw errno(dst.node.children ? "EISDIR" : "ENOTDIR");
            }
            append(["move", src.parent.id, src.name, dst.parent.id,
                dst.name, src.node.id, dst.node?.id || 0, Date.now()]);
            if (dst.node) await retire(dst.node);
        }
        function link(from, to) {
            const source = lookup(from), dst = parentFor(to);
            if (source.children) throw errno("EPERM");
            if (!source.links) throw errno("ENOENT");
            if (dst.node) throw errno("EEXIST");
            append(["link", dst.parent.id, dst.name, source.id, Date.now()]);
        }
        function setMode(node, mode) {
            if (!node.links) throw errno("ENOENT");
            append(["chmod", node.id, mode & 0o777]);
        }
        const logs = new Map(), logDecoder = new TextDecoder();
        function stdout(fd, buffer) {
            if (fd !== 1 && fd !== 2) throw errno("EBADF");
            let value = (logs.get(fd) || "") + logDecoder.decode(buffer);
            const last = value.lastIndexOf("\n");
            if (last >= 0) {
                (fd === 2 ? console.error : console.log)(value.slice(0, last));
                value = value.slice(last + 1);
            }
            logs.set(fd, value);
            return buffer.length;
        }
        function runSerialized(fn, allowPoisoned = false) {
            const call = serial.then(() => {
                if (sealed) throw errno("EBADF", "TreeDB OPFS mount closed");
                if (poisoned && !allowPoisoned) throw errno("EIO", "TreeDB OPFS journal requires reopen");
                return fn();
            });
            serial = call.catch(() => {});
            return call.catch(err => { throw translate(err); });
        }
        function callbacks(fn) {
            return (...args) => {
                const callback = args.pop();
                runSerialized(() => fn(...args), fn === close)
                    .then(value => callback(null, value), error => callback(error));
            };
        }
        const methods = {
            open, close, readdir: path => {
                const node = lookup(path);
                if (!node.children || !node.links) throw errno("ENOTDIR");
                return [...node.children.keys()].sort();
            },
            stat: async path => stat(lookup(path)), lstat: async path => stat(lookup(path)),
            fstat: async fd => stat(descriptor(fd).node),
            mkdir: (path, mode) => {
                const {parent, name, node} = parentFor(path);
                if (node) throw errno("EEXIST");
                append(["add", parent.id, name, nextID, 1, mode & 0o777, Date.now()]);
            },
            read: (fd, buffer, offset, length, pos) => {
                if (fd === 0) return 0;
                const d = fdOperation(fd, false);
                const bytes = bufRange(buffer, offset, length);
                const at = positionOnly(pos === null ? d.position : pos);
                const n = d.node.io.read(bytes, {at});
                if (pos === null) d.position += n;
                return n;
            },
            write: (fd, buffer, offset, length, pos) => {
                const bytes = bufRange(buffer, offset, length);
                if (fd === 1 || fd === 2) return stdout(fd, bytes);
                const d = fdOperation(fd, true);
                const at = positionOnly(d.append ? d.node.io.getSize() : pos === null ? d.position : pos);
                const n = writeFull(d.node.io, bytes, at);
                if (pos === null) d.position = at + n;
                d.node.mtime = Date.now();
                return n;
            },
            fsync: fd => {
                const {node} = descriptor(fd);
                if (node.children) journal.flush();
                else node.io.flush();
            },
            ftruncate: (fd, len) => {
                const {node} = fdOperation(fd, true);
                node.io.truncate(positionOnly(len));
                node.mtime = Date.now();
            },
            truncate: async (path, len) => {
                const node = lookup(path);
                if (node.children) throw errno("EISDIR");
                try {
                    const io = await openIO(node);
                    io.truncate(positionOnly(len));
                    node.mtime = Date.now();
                    // A path truncate has no returned fd for an independent sync.
                    io.flush();
                } finally { await retire(node); }
            },
            unlink: path => unlink(path, false), rmdir: path => unlink(path, true), rename, link,
            chmod: (path, mode) => setMode(lookup(path), mode),
            fchmod: (fd, mode) => setMode(descriptor(fd).node, mode),
        };
        const api = {constants, writeSync: stdout, treedbOPFS: 1};
        for (const [key, fn] of Object.entries(methods)) api[key] = callbacks(fn);
        for (const method of ["chown", "fchown", "lchown", "readlink", "symlink", "utimes"]) {
            api[method] = callbacks(() => { throw errno("ENOSYS"); });
        }
        // Both read and write DB sessions are protected by the outer exclusive Web
        // Lock; this per-inode lock prevents a second Go DB in the same worker.
        // A duplicate descriptor is not implicitly an independent lock owner.
        api.treedbLock = fd => {
            const d = fds.get(fd);
            if (!d || d.node.children || !d.node.links) return "EBADF";
            if (inodeLocks.has(d.node.id)) return "EBUSY";
            inodeLocks.set(d.node.id, fd);
            return "";
        };
        api.treedbUnlock = fd => {
            const d = fds.get(fd);
            if (!d || inodeLocks.get(d.node.id) !== fd) return "EBADF";
            inodeLocks.delete(d.node.id);
            return "";
        };
        globalThis.fs = api;
        globalThis.process ||= {
            getuid() { return 0; }, getgid() { return 0; }, geteuid() { return 0; }, getegid() { return 0; },
            getgroups() { return []; }, pid: 1, ppid: 0, umask() { return 0o077; },
            cwd() { return "/"; }, chdir(path) { if (path !== "/") throw errno("ENOSYS"); }
        };
        globalThis.path ||= {resolve(...items) {
            const merged = [];
            for (const item of items) {
                if (item.startsWith("/")) merged.length = 0;
                for (const p of parts(item || ".")) {
                    if (p === "..") merged.pop();
                    else merged.push(p);
                }
            }
            return "/" + merged.join("/");
        }};

        // --- High-level serialized OPFS helpers for streaming pack hydration ---

        function ensureDirSync(dirPath, mode = 0o755) {
            const list = parts(dirPath);
            let cur = root;
            for (const seg of list) {
                if (!validName(seg)) throw errno("EINVAL", "invalid directory segment: " + seg);
                let child = cur.children.get(seg);
                if (!child) {
                    child = append(["add", cur.id, seg, nextID, 1, mode & 0o777, Date.now()]);
                } else if (!child.children) {
                    throw errno("ENOTDIR", "path component is not a directory: " + seg);
                }
                cur = child;
            }
            return cur;
        }

        function ensureParentDirSync(filePath) {
            const list = parts(filePath);
            if (list.length === 0) throw errno("EINVAL", "empty path");
            if (list.length > 1) {
                ensureDirSync("/" + list.slice(0, -1).join("/"));
            }
        }

        async function removeTreeInner(parent, name, node) {
            if (node.children) {
                for (const [childName, childNode] of [...node.children.entries()]) {
                    await removeTreeInner(node, childName, childNode);
                }
            }
            append(["remove", parent.id, name, node.id, Date.now()]);
            await retire(node);
        }

        return {
            mkdirp(dirPath) {
                return runSerialized(() => { ensureDirSync(dirPath); });
            },
            readMarker(markerPath) {
                return runSerialized(async () => {
                    let node;
                    try { node = lookup(markerPath); }
                    catch (err) {
                        if (err?.code === "ENOENT") return null;
                        throw err;
                    }
                    if (node.children) throw errno("EISDIR");
                    const fd = await open(markerPath, O_RDONLY, 0);
                    try {
                        const d = descriptor(fd);
                        const size = d.node.io.getSize();
                        if (size === 0) return "";
                        const buf = new Uint8Array(size);
                        let off = 0;
                        while (off < size) {
                            const n = d.node.io.read(buf.subarray(off), {at: off});
                            if (!Number.isSafeInteger(n) || n <= 0) break;
                            off += n;
                        }
                        return decode.decode(buf.subarray(0, off));
                    } finally {
                        await close(fd);
                    }
                });
            },
            writeMarker(markerPath, text) {
                return runSerialized(async () => {
                    ensureParentDirSync(markerPath);
                    const bytes = encode.encode(String(text));
                    const fd = await open(markerPath, O_WRONLY | O_CREAT | O_TRUNC, 0o644);
                    try {
                        const d = descriptor(fd);
                        if (bytes.length > 0) writeFull(d.node.io, bytes, 0);
                        d.node.io.flush();
                        d.node.mtime = Date.now();
                    } finally {
                        await close(fd);
                    }
                });
            },
            removePath(targetPath) {
                return runSerialized(async () => {
                    let info;
                    try { info = parentFor(targetPath); }
                    catch (err) {
                        if (err?.code === "ENOENT") return;
                        throw err;
                    }
                    if (!info.node) return;
                    await removeTreeInner(info.parent, info.name, info.node);
                });
            },
            resetDir(dirPath) {
                return runSerialized(async () => {
                    const list = parts(dirPath);
                    if (list.length === 0) {
                        for (const [name, child] of [...root.children.entries()]) {
                            await removeTreeInner(root, name, child);
                        }
                        return;
                    }
                    const node = ensureDirSync(dirPath);
                    for (const [name, child] of [...node.children.entries()]) {
                        await removeTreeInner(node, name, child);
                    }
                });
            },
            openForWrite(filePath) {
                return runSerialized(async () => {
                    ensureParentDirSync(filePath);
                    return await open(filePath, O_WRONLY | O_CREAT | O_TRUNC, 0o644);
                });
            },
            writeChunk(fd, chunk) {
                return runSerialized(() => {
                    if (!chunk || chunk.length === 0) return 0;
                    const bytes = chunk instanceof Uint8Array ? chunk : new Uint8Array(chunk);
                    const d = fdOperation(fd, true);
                    const n = writeFull(d.node.io, bytes, d.position);
                    d.position += n;
                    d.node.mtime = Date.now();
                    return n;
                });
            },
            closeWrite(fd) {
                return runSerialized(async () => {
                    const d = descriptor(fd);
                    if (d.node.io) d.node.io.flush();
                    await close(fd);
                }, true);
            },
            async writeStreamFile(filePath, chunks) {
                const fd = await this.openForWrite(filePath);
                try {
                    if (chunks && typeof chunks[Symbol.asyncIterator] === "function") {
                        for await (const chunk of chunks) {
                            await this.writeChunk(fd, chunk);
                        }
                    } else if (chunks && typeof chunks[Symbol.iterator] === "function") {
                        for (const chunk of chunks) {
                            await this.writeChunk(fd, chunk);
                        }
                    } else if (chunks instanceof Uint8Array) {
                        await this.writeChunk(fd, chunks);
                    }
                } finally {
                    await this.closeWrite(fd);
                }
            },
            dirStats(dirPath) {
                return runSerialized(async () => {
                    let rootNode;
                    try { rootNode = lookup(dirPath); }
                    catch (err) {
                        if (err?.code === "ENOENT") return { totalBytes: 0, fileCount: 0, indexDbBytes: 0 };
                        throw err;
                    }
                    let totalBytes = 0;
                    let fileCount = 0;
                    let indexDbBytes = 0;
                    async function walkNode(node, name) {
                        if (node.children) {
                            for (const [childName, childNode] of node.children.entries()) {
                                await walkNode(childNode, childName);
                            }
                            return;
                        }
                        const info = await stat(node);
                        const sz = Number(info.size) || 0;
                        totalBytes += sz;
                        fileCount++;
                        if (name === "index.db") indexDbBytes += sz;
                    }
                    await walkNode(rootNode, rootNode.name);
                    return { totalBytes, fileCount, indexDbBytes };
                });
            },
            async release() {
                if (sealed) return;
                sealed = true;
                await serial;
                try {
                    for (const fd of [...fds.keys()]) await close(fd);
                } finally {
                    try { journal.close(); } finally { unlock(); }
                }
                await lockTask;
            }
        };
    } catch (error) {
        try { journal?.close(); } finally { unlock(); }
        throw translate(error);
    }
};
