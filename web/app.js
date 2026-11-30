// ============================================================================
// DJOneRelay 网页直刷 —— 浏览器内实现 ADB 协议（基于 WebUSB），零第三方依赖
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
const KEY_PRIV = "djonrelay.adb.priv";
const KEY_PUB = "djonrelay.adb.pub";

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
                await this.send(A_AUTH, 3, 0, enc.encode(toB64(new Uint8Array(spki)) + " djonrelay@web\u0000"));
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


// ---------- 页面逻辑：一键刷机 ----------
const $ = id => document.getElementById(id);
const state = { adb: null, manifest: null, deviceId: "" };

const STEPS = ["st1", "st2", "st3", "st4"];
function stepTo(i, stateName) {
    // i: 1..4；stateName: doing|done
    for (let k = 1; k <= 4; k++) {
        const el = $(STEPS[k - 1]);
        el.classList.remove("doing", "done");
        if (k < i || (k === i && stateName === "done")) el.classList.add("done");
        else if (k === i) el.classList.add(stateName);
    }
}
function progress(pct, text) {
    $("bar").style.width = pct + "%";
    $("phaseText").textContent = text;
}
function logLine(s) {
    const el = $("log");
    el.textContent += s + "\n";
    el.scrollTop = el.scrollHeight;
}

async function loadManifest() {
    const r = await fetch("/payload/MANIFEST.json");
    if (!r.ok) throw new Error("MANIFEST.json 加载失败（" + r.status + "），请确认服务端 payload 目录");
    state.manifest = await r.json();
}

async function sha256Hex(bytes) {
    const h = await crypto.subtle.digest("SHA-256", bytes);
    return [...new Uint8Array(h)].map(b => b.toString(16).padStart(2, "0")).join("");
}

async function readSerial(adb) {
    for (const prop of ["persist.usb.serialno", "ro.serialno", "sys.usb.serialno"]) {
        try {
            const out = (await adb.shell("getprop " + prop)).trim();
            if (out && /^[0-9A-Za-z:\-]{4,}$/.test(out)) return out;
        } catch (e) { /* 继续尝试 */ }
    }
    return "";
}

// 一键主流程
async function oneClick() {
    const btn = $("btnOneClick");
    btn.disabled = true;
    $("flow").style.display = "block";
    $("resultCard").style.display = "none";
    $("serialAsk").style.display = "none";
    progress(0, "等待选择设备…");
    try {
        // ---- STEP 1：连接 + 读序列号 ----
        stepTo(1, "doing");
        progress(4, "请在浏览器弹窗中选择模块…");
        const usb = await navigator.usb.requestDevice({
            filters: [{ vendorId: 0x2ca3 }, { vendorId: 0x18d1 }],
        });
        const adb = new Adb(usb);
        await adb.attach();
        state.adb = adb;
        logLine("✅ ADB 握手完成：" + (usb.productName || "4G 模块"));

        let serial = await readSerial(adb);
        if (!serial) {
            // 序列号读不到：内联补填后继续
            $("serialAsk").style.display = "block";
            progress(8, "等待填写设备号…");
            serial = await new Promise(resolve => {
                $("btnSerialGo").onclick = () => resolve($("deviceId").value.trim());
            });
            $("serialAsk").style.display = "none";
            if (!serial) throw new Error("未提供设备号");
        }
        state.deviceId = serial;
        logLine("✅ 设备号：" + serial);
        stepTo(1, "done");

        // ---- STEP 2：注册 Token ----
        stepTo(2, "doing");
        progress(15, "注册设备、领取 Token…");
        const resp = await fetch("/api/token", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ deviceId: serial }),
        });
        if (!resp.ok) throw new Error("Token 注册失败（" + resp.status + "）");
        const { token } = await resp.json();
        logLine("✅ Token：" + token.slice(0, 8) + "…");
        stepTo(2, "done");

        // ---- STEP 3：推送载荷 ----
        stepTo(3, "doing");
        progress(20, "在模块上建目录…");
        await adb.shell(
            "mkdir -p /data/djonrelay/bin /data/djonrelay/log /data/djonrelay/kernel /data/djonrelay/voice-runtime /data/djonrelay-setup/etc");
        const entries = Object.entries(state.manifest.files);
        let done = 0;
        for (const [rel, meta] of entries) {
            progress(20 + Math.round((done / entries.length) * 62), "推送 " + rel + " …");
            const r = await fetch("/payload/" + rel);
            if (!r.ok) throw new Error(rel + " 下载失败（" + r.status + "）");
            const bytes = new Uint8Array(await r.arrayBuffer());
            const hex = await sha256Hex(bytes);
            if (hex !== meta.sha256) throw new Error(rel + " sha256 校验不符");
            const dest = rel.startsWith("etc/") || rel === "install.sh"
                ? "/data/djonrelay-setup/" + rel
                : "/data/djonrelay/" + rel;
            const exec = rel === "djonrelay-device" || rel === "djonrelay-agent" || rel === "run.sh" || rel === "install.sh";
            await adb.push(dest, bytes, exec ? 0o100755 : 0o100644);
            logLine("  ↑ " + rel + " · " + bytes.length + " 字节");
            done++;
        }
        // 写 token / server 配置
        progress(84, "写入 Token 与配置…");
        await adb.push("/data/djonrelay/token", enc.encode(token), 0o100600);
        const server = $("serverAddr").value.trim();
        if (server) await adb.push("/data/djonrelay/server", enc.encode(server), 0o100644);
        stepTo(3, "done");

        // ---- STEP 4：安装自启 ----
        stepTo(4, "doing");
        progress(90, "安装开机自启并清理…");
        const out = await adb.shell("sh /data/djonrelay-setup/install.sh /data/djonrelay-setup");
        logLine(out.trim() || "install.sh 执行完成");
        stepTo(4, "done");

        // ---- 完成 ----
        progress(100, "✅ 全部完成，模块通电即上线");
        $("tokenOut").textContent = token;
        $("resultCard").style.display = "block";
        $("resultCard").scrollIntoView({ behavior: "smooth", block: "center" });
        try { fetch("/api/flash/report", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ deviceId: serial }) }); } catch (e) { }
    } catch (e) {
        logLine("❌ " + e.message);
        progress(0, "❌ " + e.message);
    } finally {
        btn.disabled = false;
        btn.textContent = "⚡ 一键刷机";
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
    $("btnOneClick").addEventListener("click", oneClick);
    $("btnQuery").addEventListener("click", queryToken);
    $("btnCopy").addEventListener("click", () => {
        navigator.clipboard.writeText($("tokenOut").textContent).then(() => {
            $("btnCopy").textContent = "已复制 ✓";
            setTimeout(() => ($("btnCopy").textContent = "复制 Token"), 1500);
        });
    });
    $("logToggle").addEventListener("click", () => {
        const el = $("log");
        const show = el.style.display !== "block";
        el.style.display = show ? "block" : "none";
        $("logToggle").textContent = show ? "▾ 收起详细日志" : "▸ 显示详细日志";
    });
});
