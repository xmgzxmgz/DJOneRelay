// ModemRelay Web 控制台 —— 经 WebSocket 网关访问模块（协议见 docs/CLIENT-PROTOCOL.md）
"use strict";

const $ = id => document.getElementById(id);
const state = {
    ws: null,          // 控制面 WS
    audio: null,       // 语音 WS（WebAudio 播放）
    connected: false,
    voice: false,
    callState: "",
};

function toast(s) {
    const t = $("toast");
    t.textContent = s;
    t.style.display = "block";
    clearTimeout(t._h);
    t._h = setTimeout(() => (t.style.display = "none"), 2200);
}

function wsBase() {
    const v = $("server").value.trim();
    if (v) return v.replace(/\/$/, "");
    const proto = location.protocol === "https:" ? "wss://" : "ws://";
    return proto + location.host;
}

// ---------- 连接 ----------
function connect() {
    const base = wsBase();
    const token = $("token").value.trim();
    if (!token) { toast("请填 Token"); return; }
    localStorage.setItem("modemrelay.server", base);
    localStorage.setItem("modemrelay.token", token);
    setProgress(false);
    const url = base + "/ws/7575?token=" + encodeURIComponent(token);
    const ws = new WebSocket(url);
    state.ws = ws;
    ws.onopen = () => {
        state.connected = true;
        $("connDot").classList.add("on");
        $("setupCard").classList.add("hidden");
        $("main").classList.remove("hidden");
        send({ op: "hello" });
        refreshStatus();
        refreshSms();
    };
    ws.onclose = () => {
        state.connected = false;
        $("connDot").classList.remove("on");
        $("setupCard").classList.remove("hidden");
        $("main").classList.add("hidden");
    };
    ws.onmessage = (e) => {
        let msg;
        try { msg = JSON.parse(e.data); } catch (err) { return; }
        handle(msg);
    };
    ws.onerror = () => toast("连接出错");
}

function send(obj) {
    if (state.ws && state.ws.readyState === 1) state.ws.send(JSON.stringify(obj));
}

function setProgress(on) { /* 占位：可加连接中动效 */ }

// ---------- 消息处理 ----------
function handle(m) {
    switch (m.ev) {
        case "hello":
            state.voice = !!m.voice;
            $("voiceHint").textContent = m.voice
                ? "语音通道可用（通话中自动连接音频）"
                : "本模块未配置语音桥，仅支持通话信令";
            break;
        case "status":
            $("stSignal").textContent = m.signal + "/31";
            $("stNet").textContent = m.net || "-";
            $("stOp").textContent = m.operator || "-";
            $("stNum").textContent = m.number || "-";
            break;
        case "sms.list":
            renderSms(m.items || []);
            break;
        case "sms.sent":
            if (m.ok) { toast("短信已发送"); $("smsText").value = ""; }
            else toast("发送失败：" + (m.err || "?"));
            break;
        case "sms.recv":
            toast("新短信：" + m.from);
            refreshSms();
            break;
        case "call.state":
            setCallState(m.state, m.number);
            break;
        case "error":
            toast("错误：" + m.what);
            break;
    }
}

// ---------- 状态 ----------
function refreshStatus() { send({ op: "status" }); }

// ---------- 短信 ----------
function refreshSms() { send({ op: "sms.list", start: 0, count: 30 }); }

function renderSms(items) {
    const box = $("smsList");
    box.innerHTML = "";
    for (const it of items) {
        const div = document.createElement("div");
        div.className = "sms" + (it.unread ? " unread" : "");
        div.innerHTML =
            '<div class="from">' + esc(it.from || "?") + "</div>" +
            '<div class="txt">' + esc(it.text || "") + "</div>" +
            '<div class="tm">' + esc(it.time || "") + ' · <a href="#" data-del="' + esc(String(it.id)) + '">删除</a></div>';
        box.appendChild(div);
    }
    box.querySelectorAll("[data-del]").forEach(a => {
        a.onclick = (e) => {
            e.preventDefault();
            send({ op: "sms.del", id: a.dataset.del });
            setTimeout(refreshSms, 400);
        };
    });
}

function esc(s) {
    return s.replace(/[&<>"']/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

function sendSms() {
    const to = $("smsTo").value.trim();
    const text = $("smsText").value;
    if (!to || !text) { toast("填收件人和内容"); return; }
    send({ op: "sms.send", to, text });
}

// ---------- 通话 ----------
function setCallState(st, number) {
    state.callState = st;
    const names = { dialing: "拨号中", ringing: "对方振铃", incoming: "来电", active: "通话中", ended: "已挂断" };
    $("callState").textContent = (names[st] || st) + (number ? " · " + number : "");
    $("btnHangup").classList.toggle("hidden", st === "ended" || st === "");
    $("btnAnswer").classList.toggle("hidden", st !== "incoming");
    if (st === "active" && state.voice) startAudio();
    if (st === "ended") stopAudio();
}

function dial() {
    const n = $("callNum").value.trim();
    if (!n) { toast("填号码"); return; }
    send({ op: "call.dial", number: n });
}
function answer() { send({ op: "call.answer" }); }
function hangup() { send({ op: "call.hangup" }); }

// ---------- 音频（实验性：WebAudio 播 8kHz PCM 下行；上行暂缺） ----------
let audioCtx = null, audioNode = null, audioWs = null;

function startAudio() {
    if (audioWs) return;
    const token = localStorage.getItem("modemrelay.token");
    audioWs = new WebSocket(wsBase() + "/ws/7580?token=" + encodeURIComponent(token));
    audioWs.binaryType = "arraybuffer";
    audioCtx = new (window.AudioContext || window.webkitAudioContext)({ sampleRate: 8000 });
    audioWs.onmessage = (e) => {
        // 8kHz 16-bit LE mono → Float32 → 播放
        const raw = new Int16Array(e.data);
        const f = new Float32Array(raw.length);
        for (let i = 0; i < raw.length; i++) f[i] = raw[i] / 32768;
        const buf = audioCtx.createBuffer(1, f.length, 8000);
        buf.copyToChannel(f, 0);
        const src = audioCtx.createBufferSource();
        src.buffer = buf;
        src.connect(audioCtx.destination);
        src.start();
    };
}

function stopAudio() {
    if (audioWs) { try { audioWs.close(); } catch (e) { } audioWs = null; }
    if (audioCtx) { try { audioCtx.close(); } catch (e) { } audioCtx = null; }
}

// ---------- UI 绑定 ----------
window.addEventListener("DOMContentLoaded", () => {
    $("server").value = localStorage.getItem("modemrelay.server") || "";
    $("token").value = localStorage.getItem("modemrelay.token") || "";
    $("btnConnect").onclick = connect;
    $("btnForget").onclick = () => {
        localStorage.removeItem("modemrelay.server");
        localStorage.removeItem("modemrelay.token");
        toast("已清除记忆");
    };
    $("btnRefresh").onclick = refreshStatus;
    $("btnSmsList").onclick = refreshSms;
    $("btnSmsSend").onclick = sendSms;
    $("btnDial").onclick = dial;
    $("btnAnswer").onclick = answer;
    $("btnHangup").onclick = hangup;
    document.querySelectorAll(".tabs button").forEach(b => {
        b.onclick = () => {
            document.querySelectorAll(".tabs button").forEach(x => x.classList.remove("on"));
            b.classList.add("on");
            ["status", "sms", "call"].forEach(t => {
                $("tab-" + t).classList.toggle("hidden", t !== b.dataset.tab);
            });
        };
    });
    // 有记忆则自动连
    if (localStorage.getItem("modemrelay.token")) connect();
});
