// memfs.js: a small in-memory file system with the Node "fs" callback API
// that Go's js/wasm runtime calls. Load it before wasm_exec.js; then
// MemFS.put("/index/name", bytes) writes files the Go program can open.
(function () {
  "use strict";
  const files = new Map(); // path -> Uint8Array
  const dirs = new Set(["/"]);
  const fds = new Map(); // fd -> {path, pos, dir}
  let nextFd = 10;
  const enc = new TextDecoder();
  let outBuf = "";

  const norm = (p) => {
    const parts = [];
    for (const s of String(p).split("/")) {
      if (!s || s === ".") continue;
      if (s === "..") parts.pop(); else parts.push(s);
    }
    return "/" + parts.join("/");
  };
  const parent = (p) => p.slice(0, p.lastIndexOf("/")) || "/";
  const err = (code) => { const e = new Error(code); e.code = code; return e; };
  const mkdirs = (p) => { for (; p !== "/"; p = parent(p)) dirs.add(p); };
  const stat = (p) => {
    const isDir = dirs.has(p);
    if (!isDir && !files.has(p)) throw err("ENOENT");
    const size = isDir ? 0 : files.get(p).length;
    return {
      dev: 1, ino: 1, mode: isDir ? 0o40755 : 0o100644, nlink: 1, uid: 0, gid: 0,
      rdev: 0, size, blksize: 4096, blocks: Math.ceil(size / 512),
      atimeMs: 0, mtimeMs: 0, ctimeMs: 0, isDirectory: () => isDir,
    };
  };
  const C = { O_WRONLY: 1, O_RDWR: 2, O_CREAT: 64, O_EXCL: 128, O_TRUNC: 512, O_APPEND: 1024, O_DIRECTORY: 65536 };
  const cb = (f) => (...a) => {
    const callback = a.pop();
    let r;
    try { r = f(...a); } catch (e) { callback(e.code ? e : err("EIO")); return; }
    callback(null, r);
  };
  const writeOut = (buf) => {
    outBuf += enc.decode(buf);
    const nl = outBuf.lastIndexOf("\n");
    if (nl !== -1) { console.log(outBuf.slice(0, nl)); outBuf = outBuf.slice(nl + 1); }
    return buf.length;
  };

  const fs = {
    constants: C,
    writeSync(fd, buf) {
      if (fd === 1 || fd === 2) return writeOut(buf);
      throw err("EBADF");
    },
    open: cb((path, flags) => {
      const p = norm(path);
      const exists = files.has(p) || dirs.has(p);
      if (exists && (flags & C.O_CREAT) && (flags & C.O_EXCL)) throw err("EEXIST");
      if (!exists) {
        if (!(flags & C.O_CREAT)) throw err("ENOENT");
        if (!dirs.has(parent(p))) throw err("ENOENT");
        files.set(p, new Uint8Array(0));
      } else if (files.has(p) && (flags & C.O_TRUNC)) files.set(p, new Uint8Array(0));
      const fd = nextFd++;
      fds.set(fd, { path: p, pos: 0, append: !!(flags & C.O_APPEND) });
      return fd;
    }),
    close: cb((fd) => { if (!fds.delete(fd)) throw err("EBADF"); }),
    fstat: cb((fd) => { const f = fds.get(fd); if (!f) throw err("EBADF"); return stat(f.path); }),
    stat: cb((path) => stat(norm(path))),
    lstat: cb((path) => stat(norm(path))),
    read: cb((fd, buf, off, len, pos) => {
      const f = fds.get(fd); if (!f) throw err("EBADF");
      const data = files.get(f.path); if (!data) throw err("EISDIR");
      const at = pos === null || pos === undefined ? f.pos : pos;
      const n = Math.max(0, Math.min(len, data.length - at));
      buf.set(data.subarray(at, at + n), off);
      if (pos === null || pos === undefined) f.pos += n;
      return n;
    }),
    write: cb((fd, buf, off, len, pos) => {
      if (fd === 1 || fd === 2) return writeOut(buf.subarray(off, off + len));
      const f = fds.get(fd); if (!f) throw err("EBADF");
      let data = files.get(f.path);
      const at = f.append ? data.length : (pos === null || pos === undefined ? f.pos : pos);
      if (at + len > data.length) { const g = new Uint8Array(at + len); g.set(data); data = g; files.set(f.path, data); }
      data.set(buf.subarray(off, off + len), at);
      if (pos === null || pos === undefined) f.pos = at + len;
      return len;
    }),
    readdir: cb((path) => {
      const p = norm(path); if (!dirs.has(p)) throw err("ENOTDIR");
      const pre = p === "/" ? "/" : p + "/", out = new Set();
      for (const k of [...files.keys(), ...dirs]) if (k !== p && k.startsWith(pre)) out.add(k.slice(pre.length).split("/")[0]);
      return [...out];
    }),
    mkdir: cb((path) => {
      const p = norm(path);
      if (dirs.has(p) || files.has(p)) throw err("EEXIST");
      if (!dirs.has(parent(p))) throw err("ENOENT");
      dirs.add(p);
    }),
    unlink: cb((path) => { if (!files.delete(norm(path))) throw err("ENOENT"); }),
    rmdir: cb((path) => { if (!dirs.delete(norm(path))) throw err("ENOENT"); }),
    rename: cb((from, to) => {
      const a = norm(from), b = norm(to);
      if (!files.has(a)) throw err("ENOENT");
      files.set(b, files.get(a)); files.delete(a);
    }),
    fsync: cb(() => {}),
    ftruncate: cb((fd, len) => {
      const f = fds.get(fd); if (!f) throw err("EBADF");
      const d = files.get(f.path), g = new Uint8Array(len); g.set(d.subarray(0, len)); files.set(f.path, g);
    }),
    truncate: cb(() => { throw err("ENOSYS"); }),
    chmod: cb(() => {}), fchmod: cb(() => {}), chown: cb(() => {}), fchown: cb(() => {}),
    lchown: cb(() => {}), utimes: cb(() => {}),
    link: cb(() => { throw err("ENOSYS"); }), symlink: cb(() => { throw err("ENOSYS"); }),
    readlink: cb(() => { throw err("EINVAL"); }),
  };

  globalThis.fs = fs;
  globalThis.MemFS = {
    put(path, bytes) { const p = norm(path); mkdirs(parent(p)); files.set(p, bytes); },
    // unpack reads the bundle written by web/pack.py:
    // repeated [u16 name length][name][u32 size][bytes], little-endian.
    unpack(dir, buf) {
      const v = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
      let i = 0, n = 0;
      while (i < buf.length) {
        const nl = v.getUint16(i, true); i += 2;
        const name = enc.decode(buf.subarray(i, i + nl)); i += nl;
        const sz = v.getUint32(i, true); i += 4;
        this.put(dir + "/" + name, buf.subarray(i, i + sz)); i += sz; n++;
      }
      return n;
    },
  };
})();
