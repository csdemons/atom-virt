"use strict";

// A minimal RFB 3.8 client: raw encoding, no VNC password (the stream is
// reachable only through atom-virt's websocket proxy, which is authenticated).
// It exists so the browser console needs no third-party bundle and no external
// websockify.
class ConsoleSession {
  constructor(canvas, url, onStatus) {
    this.canvas = canvas;
    this.ctx = canvas.getContext("2d");
    this.url = url;
    this.onStatus = onStatus || function () {};
    this.buf = new Uint8Array(0);
    this.state = "banner";
    this.width = 0;
    this.height = 0;
    this.image = null;
    this.ws = null;
    this.buttons = 0;
  }

  open() {
    this.ws = new WebSocket(this.url);
    this.ws.binaryType = "arraybuffer";
    this.ws.onopen = () => this.onStatus("connecting", "соединение установлено");
    this.ws.onmessage = (event) => {
      this.append(new Uint8Array(event.data));
      this.parse();
    };
    this.ws.onclose = () => {
      this.onStatus("closed", "соединение закрыто");
      this.onStatus = function () {};
    };
    this.ws.onerror = () => this.onStatus("error", "ошибка соединения");
  }

  close() {
    if (this.ws) this.ws.close();
  }

  // --- transport ---------------------------------------------------------

  append(bytes) {
    const merged = new Uint8Array(this.buf.length + bytes.length);
    merged.set(this.buf, 0);
    merged.set(bytes, this.buf.length);
    this.buf = merged;
  }

  take(n) {
    const out = this.buf.slice(0, n);
    this.buf = this.buf.slice(n);
    return out;
  }

  view() {
    return new DataView(this.buf.buffer, this.buf.byteOffset, this.buf.byteLength);
  }

  send(bytes) {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) this.ws.send(bytes);
  }

  sendString(text) {
    const bytes = new Uint8Array(text.length);
    for (let i = 0; i < text.length; i++) bytes[i] = text.charCodeAt(i) & 0xff;
    this.send(bytes);
  }

  // --- protocol ----------------------------------------------------------

  parse() {
    for (;;) {
      if (this.state === "banner") {
        if (this.buf.length < 12) return;
        const banner = String.fromCharCode.apply(null, this.take(12));
        if (banner.indexOf("RFB ") !== 0) {
          this.onStatus("error", "сервер не поддерживает RFB: " + banner.trim());
          return;
        }
        this.sendString("RFB 003.008\n");
        this.state = "security";
      } else if (this.state === "security") {
        if (this.buf.length < 1) return;
        const count = this.buf[0];
        if (count === 0) {
          this.onStatus("error", "VNC-сервер отказал в подключении");
          return;
        }
        // The count byte is consumed together with the list, so a partial
        // packet does not lose it.
        if (this.buf.length < 1 + count) return;
        const types = Array.from(this.take(1 + count).slice(1));
        if (types.indexOf(1) === -1) {
          this.onStatus("error", "нужен пароль VNC (типы: " + types.join(", ") + ")");
          return;
        }
        this.send(new Uint8Array([1]));
        this.state = "auth";
      } else if (this.state === "auth") {
        if (this.buf.length < 4) return;
        const result = this.view().getUint32(0);
        this.take(4);
        if (result !== 0) {
          this.onStatus("error", "VNC отклонил подключение");
          return;
        }
        // RFB 3.8: the client answers SecurityResult with ClientInit, a single
        // byte holding the shared flag. Without it the server never sends
        // ServerInit and the console stays black - the classic ClientInit bug.
        this.send(new Uint8Array([1])); // shared: do not disconnect other viewers
        this.state = "init";
      } else if (this.state === "init") {
        if (this.buf.length < 24) return;
        const dv = this.view();
        const nameLen = dv.getUint32(20);
        if (this.buf.length < 24 + nameLen) return;
        this.width = dv.getUint16(0);
        this.height = dv.getUint16(2);
        this.take(24 + nameLen);

        this.canvas.width = this.width;
        this.canvas.height = this.height;
        this.image = this.ctx.createImageData(this.width, this.height);

        this.sendPixelFormat();
        this.sendEncodings();
        this.requestUpdate(false);
        this.state = "update";
        this.onStatus("ready", this.width + "×" + this.height);
      } else if (this.state === "update") {
        if (!this.parseUpdate()) return;
      } else {
        return;
      }
    }
  }

  sendPixelFormat() {
    const b = new Uint8Array(20);
    const dv = new DataView(b.buffer);
    b[0] = 0; // SetPixelFormat
    dv.setUint8(4, 32); // bits per pixel
    dv.setUint8(5, 24); // depth
    dv.setUint8(6, 0); // little endian
    dv.setUint8(7, 1); // true colour
    dv.setUint16(8, 255);
    dv.setUint16(10, 255);
    dv.setUint16(12, 255);
    dv.setUint8(14, 0); // red shift  -> bytes R,G,B,0
    dv.setUint8(15, 8);
    dv.setUint8(16, 16);
    this.send(b);
  }

  sendEncodings() {
    const b = new Uint8Array(8);
    const dv = new DataView(b.buffer);
    b[0] = 2; // SetEncodings
    dv.setUint16(2, 1);
    dv.setInt32(4, 0); // Raw
    this.send(b);
  }

  requestUpdate(incremental) {
    const b = new Uint8Array(10);
    const dv = new DataView(b.buffer);
    b[0] = 3; // FramebufferUpdateRequest
    b[1] = incremental ? 1 : 0;
    dv.setUint16(6, this.width);
    dv.setUint16(8, this.height);
    this.send(b);
  }

  parseUpdate() {
    if (this.buf.length < 1) return false;
    const type = this.buf[0];

    if (type === 0) {
      if (this.buf.length < 4) return false;
      const dv = this.view();
      const rects = dv.getUint16(2);
      let offset = 4;
      const parts = [];

      for (let i = 0; i < rects; i++) {
        if (this.buf.length < offset + 12) return false;
        const x = dv.getUint16(offset);
        const y = dv.getUint16(offset + 2);
        const w = dv.getUint16(offset + 4);
        const h = dv.getUint16(offset + 6);
        const encoding = dv.getInt32(offset + 8);
        offset += 12;
        if (encoding !== 0) {
          this.onStatus("error", "неподдерживаемая кодировка " + encoding);
          return false;
        }
        const size = w * h * 4;
        if (this.buf.length < offset + size) return false;
        parts.push({ x: x, y: y, w: w, h: h, at: offset });
        offset += size;
      }

      for (const r of parts) this.blit(r, this.buf.subarray(r.at, r.at + r.w * r.h * 4));
      this.take(offset);
      this.ctx.putImageData(this.image, 0, 0);
      this.requestUpdate(true);
      return true;
    }

    if (type === 1) {
      if (this.buf.length < 6) return false;
      const n = this.view().getUint16(4);
      const size = 6 + n * 6;
      if (this.buf.length < size) return false;
      this.take(size);
      return true;
    }

    if (type === 2) {
      this.take(1);
      return true;
    }

    if (type === 3) {
      if (this.buf.length < 8) return false;
      const len = this.view().getUint32(4);
      if (this.buf.length < 8 + len) return false;
      this.take(8 + len);
      return true;
    }

    this.take(1);
    return true;
  }

  blit(rect, data) {
    const img = this.image;
    if (!img) return;
    for (let row = 0; row < rect.h; row++) {
      const src = row * rect.w * 4;
      let dst = ((rect.y + row) * this.width + rect.x) * 4;
      for (let col = 0; col < rect.w; col++) {
        const s = src + col * 4;
        img.data[dst] = data[s];
        img.data[dst + 1] = data[s + 1];
        img.data[dst + 2] = data[s + 2];
        img.data[dst + 3] = 255;
        dst += 4;
      }
    }
  }

  // --- input -------------------------------------------------------------

  pointerCoords(event) {
    const rect = this.canvas.getBoundingClientRect();
    const x = Math.round(((event.clientX - rect.left) / rect.width) * this.width);
    const y = Math.round(((event.clientY - rect.top) / rect.height) * this.height);
    return {
      x: Math.max(0, Math.min(this.width - 1, x)),
      y: Math.max(0, Math.min(this.height - 1, y)),
    };
  }

  sendPointer(mask, x, y) {
    const b = new Uint8Array(6);
    const dv = new DataView(b.buffer);
    b[0] = 5;
    b[1] = mask;
    dv.setUint16(2, x);
    dv.setUint16(4, y);
    this.send(b);
  }

  sendKey(down, keysym) {
    if (!keysym) return;
    const b = new Uint8Array(8);
    const dv = new DataView(b.buffer);
    b[0] = 4;
    b[1] = down ? 1 : 0;
    dv.setUint32(4, keysym >>> 0);
    this.send(b);
  }

  static keysym(event) {
    const named = {
      Enter: 0xff0d, Backspace: 0xff08, Tab: 0xff09, Escape: 0xff1b, Delete: 0xffff,
      ArrowLeft: 0xff51, ArrowUp: 0xff52, ArrowRight: 0xff53, ArrowDown: 0xff54,
      Home: 0xff50, End: 0xff57, PageUp: 0xff55, PageDown: 0xff56, Insert: 0xff63,
      ShiftLeft: 0xffe1, ShiftRight: 0xffe1, ControlLeft: 0xffe3, ControlRight: 0xffe3,
      AltLeft: 0xffe9, AltRight: 0xffe9, MetaLeft: 0xffeb, MetaRight: 0xffeb,
      CapsLock: 0xffe5, Space: 0x20,
    };
    if (named[event.code]) return named[event.code];
    const fn = /^F([1-9]|1[0-2])$/.exec(event.key);
    if (fn) return 0xffbe + Number(fn[1]) - 1;
    if (event.key && event.key.length === 1) return event.key.charCodeAt(0);
    return 0;
  }

  sendCtrlAltDel() {
    const combo = [0xffe3, 0xffe9, 0xffff];
    for (const k of combo) this.sendKey(true, k);
    for (const k of combo.slice().reverse()) this.sendKey(false, k);
  }

  bindInput() {
    const canvas = this.canvas;

    canvas.addEventListener("mousemove", (e) => {
      const p = this.pointerCoords(e);
      this.sendPointer(this.buttons, p.x, p.y);
    });
    canvas.addEventListener("mousedown", (e) => {
      const bits = { 0: 1, 1: 2, 2: 4 }[e.button] || 0;
      this.buttons |= bits;
      const p = this.pointerCoords(e);
      this.sendPointer(this.buttons, p.x, p.y);
      e.preventDefault();
    });
    canvas.addEventListener("mouseup", (e) => {
      const bits = { 0: 1, 1: 2, 2: 4 }[e.button] || 0;
      this.buttons &= ~bits;
      const p = this.pointerCoords(e);
      this.sendPointer(this.buttons, p.x, p.y);
      e.preventDefault();
    });
    canvas.addEventListener("contextmenu", (e) => e.preventDefault());
    canvas.addEventListener("wheel", (e) => {
      const p = this.pointerCoords(e);
      const mask = this.buttons | (e.deltaY < 0 ? 8 : 16);
      this.sendPointer(mask, p.x, p.y);
      this.sendPointer(this.buttons, p.x, p.y);
      e.preventDefault();
    }, { passive: false });

    canvas.addEventListener("keydown", (e) => {
      this.sendKey(true, ConsoleSession.keysym(e));
      if (e.key === "Tab" || e.key.indexOf("Arrow") === 0 || e.key === "Backspace") e.preventDefault();
    });
    canvas.addEventListener("keyup", (e) => {
      this.sendKey(false, ConsoleSession.keysym(e));
      e.preventDefault();
    });
  }
}
