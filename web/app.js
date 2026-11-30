// ============================================================================
// ModemRelay 网页直刷 —— 浏览器内实现 ADB 协议（基于 WebUSB），零第三方依赖
//
// 能力：
//   - WebUSB 打开模块的 ADB 接口，完成 CNXN/AUTH 握手（RSA 签名，密钥存
//     localStorage，首次连接模块会提示授权）
//   - shell 服务：在模块上执行命令（mkdir / 运行 install.sh）
//   - sync 服务：把载荷文件逐个 push 到最终路径（不占双份空间）
//
// 仅支持 Chrome / Edge（需要 WebUSB）。
// ============================================================================

// ---------- ADB 常量 ----------
const A_CNXN = 0x434e584e;
const A_AUTH = 0x41555448;
const A_OPEN = 0x4f50454e;
const A_OKAY = 0x4f4b4159;
const A_CLSE = 0x434c5345;
const A_WRTE = 0x57525445;

const S_SEND = 0x53454e44;
const S_DATA = 0x44415441;
const S_DONE = 0x444f4e45;
const S_OKAY = 0x4f4b4159;
const S_FAIL = 0x4641494c;

const MAX_PAYLOAD = 256 * 1024;

const enc = new TextEncoder();
const dec = new TextDecoder();

function u32(v) {
    const b = new Uint8Array(4);
    new DataView(b.buffer).setUint32(0, v >>> 0, true);
    return b;
}

function concat(...arrs) {
    const total = arrs.reduce((s, a) => s + a.length, 0);
    const out = new Uint8Array(total);
    let off = 0;
    for (const a of arrs) { out.set(a, off); off += a.length; }
    return out;
}

function toB64(bytes) {
    let s = "";
    for (const b of bytes) s += String.fromCharCode(b);
    return btoa(s);
}

class AdbError extends Error {}

// ---------- RSA 密钥（ADB 主机密钥，存 localStorage） ----------
const KEY_PRIV = "modemrelay.adb.priv";
const KEY_PUB = "modemrelay.adb.pub";

async function loadAdbKey() {
    let privJwk = null, pubJwk = null;
    try {
        privJwk = JSON.parse(localStorage.getItem(KEY_PRIV) || "null");
        pubJwk = JSON.parse(localStorage.getItem(KEY_PUB) || "null");
    } catch (e) { /* 重新生成 */ }
    if (!privJwk || !pubJwk) {
        const kp = await crypto.subtle.generateKey(
            { name: "RSASSA-PKCS1-v1_5", modulusLength: 2048, publicExponent: new Uint8Array([1, 0, 1]), hash: "SHA-1" },
            true, ["sign", "verify"]);
        privJwk = await crypto.subtle.exportKey("jwk", kp.privateKey);
        pubJwk = await crypto.subtle.exportKey("jwk", kp.publicKey);
        localStorage.setItem(KEY_PRIV, JSON.stringify(privJwk));
        localStorage.setItem(KEY_PUB, JSON.stringify(pubJwk));
    }
    const priv = await crypto.subtle.importKey("jwk", privJwk, { name: "RSASSA-PKCS1-v1_5", hash: "SHA-1" }, true, ["sign"]);
    const pub = await crypto.subtle.importKey("jwk", pubJwk, { name: "RSASSA-PKCS1-v1_5", hash: "SHA-1" }, true, ["verify"]);
    return { priv, pub };
}

// ---------- ADB over WebUSB ----------
class Adb {
    constructor(usbDevice) {
        this.usb = usbDevice;
        this.localId = 0;
        this.epIn = null;
        this.epOut = null;
    }

    async attach() {
        await this.usb.open();
        await this.usb.selectConfiguration(1);
        let chosen = null;
        for (const iface of this.usb.configuration.interfaces) {
            for (const alt of iface.alternates) {
                const eps = alt.endpoints.filter(e => e.type === "bulk");
                if (eps.length >= 2 &&
                    eps.some(e => e.direction === "in") &&
                    eps.some(e => e.direction === "out")) {
                    chosen = { iface, alt };
                    break;
                }
            }
            if (chosen) break;
        }
        if (!chosen) throw new AdbError("未找到 ADB 接口（模块可能不在 ADB 模式，请先用客户端工具切回带 ADB 的模式）");
        await this.usb.claimInterface(chosen.iface.interfaceNumber, true);
        this.epIn = chosen.alt.endpoints.find(e => e.direction === "in").endpointNumber;
        this.epOut = chosen.alt.endpoints.find(e => e.direction === "out").endpointNumber;
        await this.handshake();
    }

    checksum(data) {
        let s = 0;
        for (let i = 0; i < data.length; i++) s = (s + data[i]) >>> 0;
        return s;
    }

    async send(cmd, arg0, arg1, data = new Uint8Array(0)) {
        const h = new ArrayBuffer(24);
        const v = new DataView(h);
        v.setUint32(0, cmd, true);
        v.setUint32(4, arg0, true);
        v.setUint32(8, arg1, true);
        v.setUint32(12, data.length, true);
        v.setUint32(16, this.checksum(data), true);
        v.setUint32(20, (cmd ^ 0xffffffff) >>> 0, true);
        await this.usb.transferOut(this.epOut, concat(new Uint8Array(h), data));
    }

    async recv() {
        const r = await this.usb.transferIn(this.epIn, 24 + MAX_PAYLOAD);
        if (r.status !== "ok") throw new AdbError("USB 读取失败: " + r.status);
        if (r.data.byteLength < 24) throw new AdbError("ADB 包不完整");
        const v = new DataView(r.data.buffer, r.data.byteOffset, r.data.byteLength);
        const cmd = v.getUint32(0, true);
        const arg0 = v.getUint32(4, true);
        const arg1 = v.getUint32(8, true);
        const len = v.getUint32(12, true);
        const data = new Uint8Array(r.data.buffer, r.data.byteOffset + 24, Math.min(len, r.data.byteLength - 24));
        return { cmd, arg0, arg1, len, data };
    }

    async handshake() {
        await this.send(A_CNXN, 0x01000001, MAX_PAYLOAD, enc.encode(""));
        let m = await this.recv();
        let signed = false;
        while (m.cmd === A_AUTH) {
            if (m.arg0 !== 1) throw new AdbError("未知 AUTH 类型 " + m.arg0);
            const key = await loadAdbKey();
            if (!signed) {
                const sig = await crypto.subtle.sign("RSASSA-PKCS1-v1_5", key.priv, m.data);
                await this.send(A_AUTH, 2, 0, new Uint8Array(sig));
                signed = true;
            } else {
                // 签名不被认可 → 上交公钥，模块会记住这台浏览器
                const spki = await crypto.subtle.exportKey("spki", key.pub);
                await this.send(A_AUTH, 3, 0, enc.encode(toB64(new Uint8Array(spki)) + " modemrelay@web\u0000"));
            }
            m = await this.recv();
        }
        if (m.cmd !== A_CNXN) throw new AdbError("ADB 握手失败（cmd=" + m.cmd + "）");
    }

    // 执行 shell 命令，返回合并的 stdout
    async shell(cmd) {
        const id = ++this.localId;
        await this.send(A_OPEN, id, 0, enc.encode("shell:" + cmd));
        let m = await this.recv();
        if (m.cmd !== A_OKAY) throw new AdbError("shell 打开失败: " + dec.decode(m.data || new Uint8Array(0)));
        const remote = m.arg0;
        let out = "";
        for (;;) {
            m = await this.recv();
            if (m.cmd === A_WRTE) {
                out += dec.decode(m.data);
                await this.send(A_OKAY, id, remote);
            } else if (m.cmd === A_CLSE) {
                break;
            } else if (m.cmd === A_OKAY) {
                continue;
            } else {
                break;
            }
        }
        return out;
    }

    async syncWrite(id, remote, payload) {
        await this.send(A_WRTE, id, remote, payload);
        const m = await this.recv();
        if (m.cmd !== A_OKAY) throw new AdbError("sync 流被拒");
    }

    // adb sync push：把 bytes 写到模块的 path
    async push(path, bytes, mode = 0o100644) {
        const id = ++this.localId;
        await this.send(A_OPEN, id, 0, enc.encode("sync:"));
        let m = await this.recv();
        if (m.cmd !== A_OKAY) throw new AdbError("sync 打开失败");
        const remote = m.arg0;

        const pathBytes = enc.encode(path + "," + mode.toString(8));
        await this.syncWrite(id, remote, concat(u32(S_SEND), u32(pathBytes.length), pathBytes));

        const CHUNK = 32 * 1024;
        for (let off = 0; off < bytes.length; off += CHUNK) {
            const chunk = bytes.subarray(off, Math.min(off + CHUNK, bytes.length));
            await this.syncWrite(id, remote, concat(u32(S_DATA), u32(chunk.length), chunk));
        }

        await this.syncWrite(id, remote, concat(u32(S_DONE), u32(Math.floor(Date.now() / 1000))));

        // 结果：WRTE 内含 sync 应答（OKAY / FAIL）
        m = await this.recv();
        if (m.cmd !== A_WRTE) throw new AdbError("sync 响应异常 cmd=" + m.cmd);
        const v = new DataView(m.data.buffer, m.data.byteOffset, m.data.byteLength);
        const sid = v.getUint32(0, true);
        if (sid === S_FAIL) {
            const l = v.getUint32(4, true);
            throw new AdbError("push 失败: " + dec.decode(m.data.subarray(8, 8 + l)));
        } else if (sid !== S_OKAY) {
            throw new AdbError("sync 应答异常 id=" + sid.toString(16));
        }
        await this.send(A_OKAY, id, remote);
        await this.send(A_CLSE, id, remote);
    }

    async close() {
        try { await this.usb.close(); } catch (e) { /* ignore */ }
    }
}

// ---------- 页面逻辑 ----------
const $ = id => document.getElementById(id);
const state = { adb: null, manifest: null };

function setProgress(pct, text) {
    $("bar").style.width = pct + "%";
    $("progressText").textContent = text;
}

function logLine(s) {
    const el = $("log");
    el.textContent += s + "\n";
    el.scrollTop = el.scrollHeight;
}

async function loadManifest() {
    const r = await fetch("/payload/MANIFEST.json");
    if (!r.ok) throw new Error("MANIFEST.json 加载失败（" + r.status + "）");
    state.manifest = await r.json();
}

async function connectDevice() {
    try {
        const usb = await navigator.usb.requestDevice({
            filters: [{ vendorId: 0x2ca3 }, { vendorId: 0x18d1 }],
        });
        setProgress(5, "连接模块…");
        const adb = new Adb(usb);
        await adb.attach();
        state.adb = adb;
        $("deviceInfo").textContent = "已连接：" + (usb.productName || "4G 模块");
        // 尝试自动读取序列号
        let serial = "";
        for (const prop of ["persist.usb.serialno", "ro.serialno", "sys.usb.serialno"]) {
            try {
                const out = (await adb.shell("getprop " + prop)).trim();
                if (out) { serial = out; break; }
            } catch (e) { /* 忽略，继续尝试 */ }
        }
        $("deviceId").value = serial;
        setProgress(10, "已连接，等待刷机");
        logLine("✅ ADB 握手完成");
    } catch (e) {
        logLine("❌ 连接失败：" + e.message);
        setProgress(0, "连接失败");
    }
}

async function sha256Hex(bytes) {
    const h = await crypto.subtle.digest("SHA-256", bytes);
    return [...new Uint8Array(h)].map(b => b.toString(16).padStart(2, "0")).join("");
}

async function doFlash() {
    if (!state.adb) { logLine("❌ 请先连接模块"); return; }
    const deviceId = $("deviceId").value.trim();
    if (!deviceId) { logLine("❌ 请填写设备号（IMEI 或序列号）"); return; }
    try {
        $("btnFlash").disabled = true;

        // 1. 向服务端预注册，拿 Token
        setProgress(15, "申请 Token…");
        const resp = await fetch("/api/token", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ deviceId }),
        });
        if (!resp.ok) throw new Error("Token 申请失败（" + resp.status + "）");
        const { token } = await resp.json();
        logLine("✅ Token 已就绪（" + token.slice(0, 8) + "…）");

        // 2. 建目录
        setProgress(20, "建目录…");
        await state.adb.shell(
            "mkdir -p /data/modemrelay/bin /data/modemrelay/log /data/modemrelay/kernel /data/modemrelay/voice-runtime /data/modemrelay-setup/etc");

        // 3. 下载 + 校验 + push 各文件
        const entries = Object.entries(state.manifest.files);
        let done = 0;
        for (const [rel, meta] of entries) {
            setProgress(20 + Math.round((done / entries.length) * 60), "推送 " + rel + "…");
            const r = await fetch("/payload/" + rel);
            if (!r.ok) throw new Error(rel + " 下载失败（" + r.status + "）");
            const bytes = new Uint8Array(await r.arrayBuffer());
            const hex = await sha256Hex(bytes);
            if (hex !== meta.sha256) throw new Error(rel + " sha256 校验不符");
            // 目标路径：etc/ 与 install.sh 进暂存目录，其余直推最终路径
            const dest = rel.startsWith("etc/") || rel === "install.sh"
                ? "/data/modemrelay-setup/" + rel
                : "/data/modemrelay/" + rel;
            const exec = rel === "modemrelay-device" || rel === "run.sh" || rel === "install.sh";
            await state.adb.push(dest, bytes, exec ? 0o100755 : 0o100644);
            logLine("  ↑ " + rel + " (" + bytes.length + " 字节)");
            done++;
        }

        // 4. 写 token / server / ports
        setProgress(85, "写配置…");
        await state.adb.push("/data/modemrelay/token", enc.encode(token), 0o100600);
        const server = $("serverAddr").value.trim();
        if (server) await state.adb.push("/data/modemrelay/server", enc.encode(server), 0o100644);

        // 5. 运行 install.sh（装自启 + 清理暂存）
        setProgress(90, "安装…");
        const out = await state.adb.shell("sh /data/modemrelay-setup/install.sh /data/modemrelay-setup");
        logLine(out.trim() || "（无输出）");

        setProgress(100, "✅ 刷机完成");
        $("tokenOut").textContent = token;
        $("resultCard").style.display = "block";
        logLine("✅ 刷机完成。重启模块后自动连云；把 Token 填进手机客户端。");
        try { fetch("/api/flash/report", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ deviceId }) }); } catch (e) { }
    } catch (e) {
        logLine("❌ 刷机失败：" + e.message);
        setProgress(0, "刷机失败");
    } finally {
        $("btnFlash").disabled = false;
    }
}

async function queryToken() {
    const id = $("queryId").value.trim();
    if (!id) return;
    const r = await fetch("/api/device/" + encodeURIComponent(id));
    const box = $("queryResult");
    if (!r.ok) {
        box.textContent = "未注册的设备";
        return;
    }
    const j = await r.json();
    box.textContent = "Token: " + j.token + (j.online ? "（在线）" : "（离线）");
}

window.addEventListener("DOMContentLoaded", () => {
    loadManifest().catch(e => logLine("⚠ " + e.message));
    $("btnConnect").addEventListener("click", connectDevice);
    $("btnFlash").addEventListener("click", doFlash);
    $("btnQuery").addEventListener("click", queryToken);
    $("btnCopy").addEventListener("click", () => {
        navigator.clipboard.writeText($("tokenOut").textContent).then(() => {
            $("btnCopy").textContent = "已复制";
            setTimeout(() => ($("btnCopy").textContent = "复制"), 1500);
        });
    });
});
