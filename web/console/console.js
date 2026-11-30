// DJOneRelay Web 控制台 —— CellDock 式五页结构（消息/通话/设备/工具/设置）
// 经 WebSocket 网关访问模块（协议见 docs/CLIENT-PROTOCOL.md）
"use strict";

const $ = id => document.getElementById(id);
const state = {
    ws: null,
    audio: null,
    connected: false,
    voice: false,
    callState: "",
    curThread: "",     // 当前打开的会话号码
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
    localStorage.setItem("simrelay.server", base);
    localStorage.setItem("simrelay.token", token);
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
        loadThreads();
        loadCallLog();
        loadRecs();
        send({ op: "forward.get" });
        send({ op: "proxy.info" });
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
            $("hSignal").textContent = m.signal + "/31";
            $("hNet").textContent = m.net || "—";
            $("hOp").textContent = m.operator || "未获取运营商";
            $("hNum").textContent = m.number || "—";
            // 信号条亮 4 档
            const lvl = Math.max(1, Math.min(4, Math.round((m.signal || 0) / 8)));
            document.querySelectorAll(".sigbars i").forEach((b, i) => {
                b.style.opacity = i < lvl ? "1" : ".22";
            });
            send({ op: "device.net" });
            break;
        case "hello":
            $("stVoice").textContent = m.voice ? "可用" : "未配置语音桥";
            break;
        case "device.net":
            $("stIP").textContent = (m.ip && m.ip.replace(/^.*"([\d.]+)".*$/, "$1")) || m.ip || "-";
            break;
        case "sms.threads":
            renderThreads(m.items || []);
            break;
        case "sms.thread":
            renderThreadMsgs(m.items || []);
            break;
        case "sms.sent":
            if (m.ok) {
                toast("短信已发送");
                $("smsText").value = ""; $("smsNewText").value = "";
                if (state.curThread) setTimeout(() => openThread(state.curThread), 500);
                else setTimeout(loadThreads, 500);
            } else toast("发送失败：" + (m.err || "?"));
            break;
        case "sms.recv":
            toast("新短信：" + m.from);
            if (state.curThread === m.from) setTimeout(() => openThread(m.from), 500);
            else setTimeout(loadThreads, 500);
            break;
        case "call.state":
            setCallState(m.state, m.number);
            break;
        case "call.log":
            renderCallLog(m.items || []);
            break;
        case "forward.cfg":
            $("fwdUrl").value = m.url || "";
            break;
        case "forward.saved":
            toast(m.ok ? "转发配置已保存到模组" : "保存失败：" + m.err);
            break;
        case "ussd.out":
            $("ussdOut").textContent = "响应：" + (m.text || "（空）");
            break;
        case "contact.list":
            renderContacts(m.items || []);
            break;
        case "contact.saved":
            toast(m.msg || "已保存");
            loadContacts();
            break;
        case "rec.list":
            renderRecs(m.items || []);
            break;
        case "rec.data":
            playRecording(m);
            break;
        case "rec.deleted":
            toast("已删除录音");
            loadRecs();
            break;
        case "proxy.info":
            $("proxyInfo").textContent =
                "状态：" + (m.on ? "运行中" : "未开启") + " · 端口 " + m.port +
                " · 当前连接 " + m.conns + " 条";
            break;
        case "error":
            toast("错误：" + m.what);
            break;
        case "at.out":
            atLogAppend((m.ok ? "» " : "✗ ") + m.cmd + "\n" + (m.text || "") + (m.err ? "\n[err] " + m.err : ""));
            break;
        case "disguise":
            $("disguiseMsg").textContent = m.ok ? (m.msg || "已写入，模块重启中") : ("失败：" + (m.err || ""));
            if (m.ok) toast("已伪装 EC25，模块重启中");
            break;
        case "sim.list":
            renderSim(m);
            break;
        case "sim.done":
            toast(m.msg || "操作完成");
            send({ op: "sim.list" });
            break;
    }
}

// ---------- 消息页 ----------
const VCODE_RE = /(?<!\d)(\d{4,8})(?!\d)/; // 简易验证码提取：4-8 位独立数字

function extractVcode(text) {
    const m = text.match(/验证码|code/i) ? text.match(VCODE_RE) : null;
    return m ? m[1] : "";
}

function loadThreads() { send({ op: "sms.threads" }); }

function renderThreads(items) {
    const box = $("threads");
    box.innerHTML = "";
    if (!items.length) {
        box.innerHTML = '<div class="hint">暂无短信会话</div>';
        return;
    }
    for (const it of items) {
        const vcode = extractVcode(it.last || "");
        const div = document.createElement("div");
        div.className = "thread";
        const digits = (it.from || "").replace(/\D/g, "");
        const avatar = esc((it.name || it.from || "?").slice(-2));
        const last = esc(it.last || "");
        div.innerHTML =
            '<div class="avatar">' + avatar + "</div>" +
            '<div class="mid"><div class="name"><span>' + esc(it.from || "?") +
            (it.unread ? '<span class="unread-badge">' + (it.unread === true ? "•" : it.unread) + "</span>" : "") +
            '</span><span class="n">' + esc(it.time || "") + "</span></div>" +
            '<div class="last">' + (vcode ? last.replace(esc(vcode), '<span class="vcode">' + esc(vcode) + "</span>") : last) + "</div></div>";
        div.onclick = () => openThread(it.from);
        box.appendChild(div);
    }
}

function openThread(from) {
    state.curThread = from;
    $("threadList").style.display = "none";
    $("composeNew").style.display = "none";
    $("btnNewMsg").style.display = "none";
    $("threadView").style.display = "block";
    $("threadFrom").textContent = from;
    send({ op: "sms.thread", from });
}

function backToThreads() {
    state.curThread = "";
    $("threadView").style.display = "none";
    $("composeNew").style.display = "none";
    $("btnNewMsg").style.display = "";
    $("threadList").style.display = "block";
    loadThreads();
}

function renderThreadMsgs(items) {
    const box = $("threadMsgs");
    box.innerHTML = "";
    for (const it of items) {
        const b = document.createElement("div");
        // 模块存储的短信都是收到的（本机没有发件箱），统一按对方气泡显示
        b.className = "bubble them";
        const vcode = extractVcode(it.text || "");
        b.innerHTML = esc(it.text || "") +
            '<div style="font-size:10px;color:#7a8694;margin-top:4px">' + esc(it.time || "") + "</div>" +
            (vcode ? '<span class="vcode-tag" data-code="' + esc(vcode) + '">验证码 ' + esc(vcode) + " · 点击复制</span>" : "");
        box.appendChild(b);
    }
    box.querySelectorAll(".vcode-tag").forEach(tag => {
        tag.onclick = () => {
            navigator.clipboard.writeText(tag.dataset.code).then(() => toast("验证码已复制：" + tag.dataset.code));
        };
    });
    box.scrollTop = box.scrollHeight;
}

function sendSms() {
    const text = $("smsText").value.trim();
    if (!state.curThread || !text) { toast("填内容"); return; }
    send({ op: "sms.send", to: state.curThread, text });
}
function sendNewSms() {
    const to = $("smsTo").value.trim();
    const text = $("smsNewText").value.trim();
    if (!to || !text) { toast("填收件人和内容"); return; }
    send({ op: "sms.send", to, text });
}

// ---------- 通话页 ----------
function setCallState(st, number) {
    state.callState = st;
    const names = { dialing: "拨号中", ringing: "对方振铃", incoming: "来电", active: "通话中", ended: "已挂断" };
    $("callState").textContent = (names[st] || st) + (number ? " · " + number : "");
    $("btnHangup").classList.toggle("hidden", st === "ended" || st === "");
    $("btnAnswer").classList.toggle("hidden", st !== "incoming");
    const kp = $("dtmfPad");
    if (kp) kp.classList.toggle("hidden", st !== "active");
    if (st === "active" && state.voice) startAudio();
    if (st === "ended") { stopAudio(); setTimeout(loadCallLog, 600); }
}

function loadCallLog() { send({ op: "call.log" }); }

function renderCallLog(items) {
    const box = $("callLog");
    box.innerHTML = "";
    if (!items.length) {
        box.innerHTML = '<div class="hint">暂无通话记录</div>';
        return;
    }
    for (const it of items.slice(0, 30)) {
        const div = document.createElement("div");
        div.className = "callrow";
        div.innerHTML =
            '<div class="ic ' + (it.direction === "in" ? "in" : "out") + '">' + (it.direction === "in" ? "↓" : "↑") + "</div>" +
            '<div class="mid"><div class="num2">' + esc(it.number || "未知") + "</div>" +
            '<div class="tm">' + esc((it.start || "").replace("T", " ").slice(5, 16)) + "</div></div>" +
            '<span class="dur">' + fmtDur(it.duration) + "</span>";
        div.onclick = () => { $("callNum").value = it.number || ""; };
        box.appendChild(div);
    }
}

function fmtDur(s) {
    s = s || 0;
    if (s < 60) return s + " 秒";
    return Math.floor(s / 60) + " 分 " + (s % 60) + " 秒";
}

function dial() {
    const n = $("callNum").value.trim();
    if (!n) { toast("填号码"); return; }
    send({ op: "call.dial", number: n });
}
function answer() { send({ op: "call.answer" }); }
function hangup() { send({ op: "call.hangup" }); }

// ---------- 设备页 ----------
function refreshStatus() { send({ op: "status" }); }

// ---------- 工具页 ----------
function atLogAppend(s) {
    const el = $("atLog");
    el.textContent += s + "\n";
    el.scrollTop = el.scrollHeight;
}
function sendAt() {
    const c = $("atCmd").value.trim();
    if (!c) return;
    send({ op: "at.cmd", cmd: c });
    $("atCmd").value = "";
}
function renderSim(m) {
    const box = $("simList");
    if (m.items) {
        box.innerHTML = m.items.map(it =>
            '<div class="thread"><div class="from"><span>' + esc(it.nickname || it.iccid) +
            " · " + (it.state === "enabled" ? "✅启用" : "停用") + "</span></div>" +
            '<div class="tm" style="font-size:11px;color:#5b636b">' + esc(it.iccid) +
            ' <a href="#" data-en="' + esc(it.iccid) + '">启用</a> · <a href="#" data-del="' + esc(it.iccid) + '">删除</a></div></div>'
        ).join("");
        box.querySelectorAll("[data-en]").forEach(a => a.onclick = (e) => { e.preventDefault(); send({ op: "sim.enable", iccid: a.dataset.en }); });
        box.querySelectorAll("[data-del]").forEach(a => a.onclick = (e) => {
            e.preventDefault();
            if (confirm("确认删除该 eSIM Profile？此操作不可逆。")) send({ op: "sim.delete", iccid: a.dataset.del });
        });
    } else if (m.text) {
        box.innerHTML = '<div class="hint" style="white-space:pre-wrap;font-family:ui-monospace,Menlo,monospace">' + esc(m.text) + "</div>";
    }
}

// ---------- 录音 ----------
function loadRecs() { send({ op: "rec.list" }); }
let playing = null;

function renderRecs(items) {
    const box = $("recList");
    box.innerHTML = "";
    if (!items.length) {
        box.innerHTML = '<div class="hint">暂无录音（通话中自动录制上下行）</div>';
        return;
    }
    for (const it of items) {
        const div = document.createElement("div");
        div.className = "recrow";
        div.innerHTML =
            '<div class="mid"><div class="nm">' + esc(it.name) + '</div>' +
            '<div class="tm">' + esc(it.time || "") + " · 约 " + fmtDur(it.dur) + " · " + Math.round(it.size / 1024) + "KB</div></div>" +
            '<button class="ghost" data-play="' + esc(it.name) + '">▶ 播放</button>' +
            '<button class="ghost" data-del="' + esc(it.name) + '">删</button>';
        box.appendChild(div);
    }
    box.querySelectorAll("[data-play]").forEach(b => b.onclick = () => { send({ op: "rec.data", name: b.dataset.play }); toast("加载中…"); });
    box.querySelectorAll("[data-del]").forEach(b => b.onclick = () => { if (confirm("删除该录音？")) send({ op: "rec.del", name: b.dataset.del }); });
}

function playRecording(m) {
    try {
        stopPlaying();
        const bin = atob(m.b64);
        const bytes = new Uint8Array(bin.length);
        for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
        audioCtx = audioCtx || new (window.AudioContext || window.webkitAudioContext)({ sampleRate: 8000 });
        audioCtx.decodeAudioData(bytes.buffer).then(buf => {
            const src = audioCtx.createBufferSource();
            src.buffer = buf;
            src.connect(audioCtx.destination);
            src.start();
            toast("播放录音");
            playing = src;
        }).catch(e => toast("解码失败：" + e.message));
    } catch (e) { toast("播放失败：" + e.message); }
}
function stopPlaying() { if (playing) { try { playing.stop(); } catch (e) { } playing = null; } }

// ---------- USSD ----------
function sendUssd() {
    const c = $("ussdCode").value.trim();
    if (!c) return;
    $("ussdOut").textContent = "查询中…";
    send({ op: "ussd.send", code: c });
}

// ---------- 联系人 ----------
function loadContacts() { send({ op: "contact.list" }); }
function renderContacts(items) {
    const box = $("contactList");
    box.innerHTML = "";
    if (!items.length) { box.innerHTML = '<div class="hint">SIM 卡暂无联系人</div>'; return; }
    for (const it of items) {
        const div = document.createElement("div");
        div.className = "thread";
        div.innerHTML =
            '<div class="mid"><div class="name"><span>' + esc(it.name || "?") + '</span>' +
            '<span class="n">' + esc(it.number || "") + '</span></div></div>' +
            '<button class="ghost" data-del="' + esc(it.index || 0) + '">删</button>';
        div.onclick = (e) => {
            if (e.target.dataset.del !== undefined && e.target.tagName === "BUTTON") return;
            $("callNum").value = it.number || "";
        };
        box.querySelectorAll("[data-del]").forEach(b => b.onclick = (e) => {
            e.stopPropagation();
            if (confirm("删除联系人？")) send({ op: "contact.del", index: parseInt(b.dataset.del) });
        });
        box.appendChild(div);
    }
}

// ---------- 代理 ----------
function refreshProxy() { send({ op: "proxy.info" }); }

// ---------- 设置页：渠道选择 ----------
function fwdBuildUrl() {
    const ch = $("fwdCh").value;
    const v = $("fwdUrl").value.trim();
    if (!v) return "";
    if (ch === "tg") return "https://api.telegram.org/" + v;         // bot<token>/sendMessage?chat_id=xxx 由用户填进 v
    return v;
}
function saveForward() { send({ op: "forward.set", url: fwdBuildUrl() }); }
function clearForward() {
    $("fwdUrl").value = "";
    send({ op: "forward.set", url: "" });
}

// ---------- 音频（实验性：WebAudio 播 8kHz PCM 下行） ----------
let audioCtx = null, audioWs = null;

function startAudio() {
    if (audioWs) return;
    const token = localStorage.getItem("simrelay.token");
    audioWs = new WebSocket(wsBase() + "/ws/7580?token=" + encodeURIComponent(token));
    audioWs.binaryType = "arraybuffer";
    audioCtx = new (window.AudioContext || window.webkitAudioContext)({ sampleRate: 8000 });
    audioWs.onmessage = (e) => {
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
function esc(s) {
    return String(s).replace(/[&<>"']/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

const TABS = ["msg", "call", "device", "tools", "settings"];

window.addEventListener("DOMContentLoaded", () => {
    $("server").value = localStorage.getItem("simrelay.server") || "";
    $("token").value = localStorage.getItem("simrelay.token") || "";
    $("btnConnect").onclick = connect;
    $("btnForget").onclick = () => {
        localStorage.removeItem("simrelay.server");
        localStorage.removeItem("simrelay.token");
        toast("已清除记忆");
    };
    $("btnThreads").onclick = loadThreads;
    $("btnBack").onclick = backToThreads;
    $("btnNewMsg").onclick = () => {
        $("threadList").style.display = "none";
        $("threadView").style.display = "none";
        $("composeNew").style.display = "block";
    };
    $("btnSmsSend").onclick = sendSms;
    $("btnSmsNewSend").onclick = sendNewSms;
    $("btnCallLog").onclick = loadCallLog;
    $("btnRefresh").onclick = refreshStatus;
    $("btnDial").onclick = dial;
    $("btnAnswer").onclick = answer;
    $("btnHangup").onclick = hangup;
    $("btnAtSend").onclick = sendAt;
    $("atCmd").addEventListener("keydown", e => { if (e.key === "Enter") sendAt(); });
    $("btnSimList").onclick = () => send({ op: "sim.list" });
    $("btnDisguise").onclick = () => {
        if (confirm("⚠️ 将把模组 USB 身份永久改写为 EC25（0x2C7C:0x0125）并重启模组。\n图传相关功能会失效，确定继续？")) {
            send({ op: "modem.disguise", confirm: true });
        }
    };
    $("btnFwdSave").onclick = saveForward;
    $("btnFwdClear").onclick = clearForward;
    $("btnRecList").onclick = loadRecs;
    $("btnUssd").onclick = sendUssd;
    $("ussdCode").addEventListener("keydown", e => { if (e.key === "Enter") sendUssd(); });
    $("btnContacts").onclick = loadContacts;
    $("btnCtAdd").onclick = () => {
        const n = $("ctName").value.trim(), num = $("ctNum").value.trim();
        if (!n || !num) { toast("填姓名与号码"); return; }
        send({ op: "contact.add", name: n, number: num });
    };
    $("btnProxy").onclick = refreshProxy;
    document.querySelectorAll(".keypad button").forEach(b => {
        b.onclick = () => send({ op: "call.dtmf", digit: b.dataset.k });
    });
    $("btnSwitch").onclick = () => {
        const base = $("server2").value.trim();
        const tok = $("token2").value.trim();
        if (base) $("server").value = base;
        if (tok) $("token").value = tok;
        if (state.ws) { try { state.ws.close(); } catch (e) { } }
        connect();
    };
    document.querySelectorAll(".nav-btn").forEach(b => {
        b.onclick = () => {
            document.querySelectorAll(".nav-btn").forEach(x => x.classList.remove("on"));
            b.classList.add("on");
            const act = b.dataset.tab;
            TABS.forEach(t => {
                const el = $("tab-" + t);
                if (!el) return;
                let show = t === act;
                if (act === "tools" && (t === "tools" || t === "tools2")) show = true;
                el.classList.toggle("hidden", !show);
            });
        };
    });
    if (localStorage.getItem("simrelay.token")) connect();
});
