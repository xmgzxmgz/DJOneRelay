// RelayClient —— DJOneRelay 客户端核心：原生 TCP + Token 认证 + JSON 行控制协议
// （协议见 docs/CLIENT-PROTOCOL.md；音频通道为裸 PCM 8k/16bit/mono）
package com.djonrelay.app

import kotlinx.coroutines.*
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import org.json.JSONArray
import org.json.JSONObject
import java.io.BufferedReader
import java.io.InputStreamReader
import java.net.InetSocketAddress
import java.net.Socket
import java.net.SocketTimeoutException

data class Status(val signal: Int = 0, val net: String = "", val operator: String = "", val number: String = "", val ip: String = "")
data class SmsItem(val id: String, val from: String, val text: String, val time: String, val unread: Boolean)
data class ThreadItem(val from: String, val last: String, val time: String, val count: Int, val unread: Boolean)
data class CallRec(val number: String, val direction: String, val start: String, val duration: Int)

class RelayClient(private val scope: CoroutineScope) {

    var server: String = ""
    var token: String = ""

    private var ctrlSocket: Socket? = null
    private var ctrlWriter: java.io.Writer? = null
    private var ctrlJob: Job? = null
    private var audioJob: Job? = null
    private var audioSocket: Socket? = null

    private val jsonLock = Any()

    val connected = MutableStateFlow(false)
    val status = MutableStateFlow(Status())
    val smsList = MutableStateFlow<List<SmsItem>>(emptyList())
    val threads = MutableStateFlow<List<ThreadItem>>(emptyList())
    val callLog = MutableStateFlow<List<CallRec>>(emptyList())
    val callState = MutableStateFlow("" to "")   // (state, number)
    val toast = MutableStateFlow("")
    val voiceCap = MutableStateFlow(false)

    // 20ms PCM 帧队列（下行，供 AudioTrack 消费）
    val downlink = Channel<ByteArray>(Channel.UNLIMITED)
    // 上行：麦克风帧送进这里
    val uplink = Channel<ByteArray>(Channel.UNLIMITED)

    fun connect(server: String, token: String) {
        this.server = server
        this.token = token
        disconnect()
        ctrlJob = scope.launch(Dispatchers.IO) { ctrlLoop() }
    }

    fun disconnect() {
        ctrlJob?.cancel()
        ctrlJob = null
        runCatching { ctrlSocket?.close() }
        ctrlSocket = null
        stopAudio()
        connected.value = false
    }

    private suspend fun ctrlLoop() {
        while (isActive) {
            try {
                val sock = Socket()
                sock.connect(InetSocketAddress(server, 7575), 8000)
                sock.soTimeout = 0
                ctrlSocket = sock
                sock.getOutputStream().apply {
                    write(("CLIENT $token\n").toByteArray())
                    flush()
                }
                val reader = BufferedReader(InputStreamReader(sock.getInputStream(), Charsets.UTF_8))
                // 等 OK
                val ok = withTimeoutOrNull(5000) { reader.readLine() } ?: ""
                if (!ok.startsWith("OK")) throw IllegalStateException("认证失败: $ok")
                connected.value = true
                send(json { "op" to "hello" })
                send(json { "op" to "status" })
                send(json { "op" to "sms.threads" })
                send(json { "op" to "call.log" })
                // 读事件循环
                while (isActive) {
                    val line = reader.readLine() ?: break
                    handle(JSONObject(line))
                }
            } catch (e: SocketTimeoutException) {
                // 重试
            } catch (e: Exception) {
                toast.value = "连接断开：${e.message}"
            }
            connected.value = false
            runCatching { ctrlSocket?.close() }
            delay(3000)
        }
    }

    private fun handle(m: JSONObject) {
        when (m.optString("ev")) {
            "hello" -> voiceCap.value = m.optBoolean("voice")
            "status" -> status.value = Status(
                m.optInt("signal"), m.optString("net"), m.optString("operator"), m.optString("number"))
            "device.net" -> {
                val s = status.value
                status.value = s.copy(ip = m.optString("ip").substringAfterLast("\"").substringBefore("\""))
            }
            "sms.threads" -> {
                val arr: JSONArray = m.optJSONArray("items") ?: JSONArray()
                threads.value = (0 until arr.length()).map { i ->
                    val it = arr.getJSONObject(i)
                    ThreadItem(it.optString("from"), it.optString("last"), it.optString("time"),
                        it.optInt("count"), it.optBoolean("unread"))
                }
            }
            "sms.thread" -> {
                val arr: JSONArray = m.optJSONArray("items") ?: JSONArray()
                smsList.value = (0 until arr.length()).map { i ->
                    val it = arr.getJSONObject(i)
                    SmsItem(it.optString("id"), it.optString("from"), it.optString("text"),
                        it.optString("time"), it.optBoolean("unread"))
                }
            }
            "call.log" -> {
                val arr: JSONArray = m.optJSONArray("items") ?: JSONArray()
                callLog.value = (0 until arr.length()).map { i ->
                    val it = arr.getJSONObject(i)
                    CallRec(it.optString("number"), it.optString("direction"),
                        it.optString("start"), it.optInt("duration"))
                }
            }
            "sms.list" -> {
                val arr: JSONArray = m.optJSONArray("items") ?: JSONArray()
                smsList.value = (0 until arr.length()).map { i ->
                    val it = arr.getJSONObject(i)
                    SmsItem(it.optString("id"), it.optString("from"), it.optString("text"),
                        it.optString("time"), it.optBoolean("unread"))
                }
            }
            "sms.recv" -> {
                toast.value = "新短信：${m.optString("from")}"
                send(json { "op" to "sms.threads" })
            }
            "call.state" -> {
                callState.value = m.optString("state") to m.optString("number")
                if (m.optString("state") == "active" && voiceCap.value) startAudio()
                if (m.optString("state") == "ended") stopAudio()
            }
            "sms.sent" -> toast.value = if (m.optBoolean("ok")) "短信已发送" else "发送失败：${m.optString("err")}"
            "error" -> toast.value = "错误：${m.optString("what")}"
        }
    }

    fun send(obj: JSONObject) {
        val s = ctrlSocket ?: return
        scope.launch(Dispatchers.IO) {
            synchronized(jsonLock) {
                runCatching {
                    s.getOutputStream().apply {
                        write((obj.toString() + "\n").toByteArray())
                        flush()
                    }
                }
            }
        }
    }

    fun refreshStatus() = send(json { "op" to "status" })
    fun refreshThreads() = send(json { "op" to "sms.threads" })
    fun openThread(from: String) = send(json { "op" to "sms.thread"; "from" to from })
    fun refreshCallLog() = send(json { "op" to "call.log" })
    fun sendSms(to: String, text: String) = send(json { "op" to "sms.send"; "to" to to; "text" to text })
    fun delSms(id: String) { send(json { "op" to "sms.del"; "id" to id }); scope.launch { delay(400); refreshThreads() } }
    fun dial(number: String) = send(json { "op" to "call.dial"; "number" to number })
    fun answer() = send(json { "op" to "call.answer" })
    fun hangup() = send(json { "op" to "call.hangup" })

    private fun json(block: MutableMap<String, Any?>.() -> Unit): JSONObject {
        val map = mutableMapOf<String, Any?>()
        map.block()
        return JSONObject(map)
    }

    // ---------- 语音（AudioTrack 播下行 / AudioRecord 采上行） ----------
    private fun startAudio() {
        audioJob = scope.launch(Dispatchers.IO) {
            try {
                val sock = Socket()
                sock.connect(InetSocketAddress(server, 7580), 8000)
                sock.getOutputStream().apply { write(("CLIENT $token\n").toByteArray()); flush() }
                audioSocket = sock
                // 下行 → Channel
                launch(Dispatchers.IO) {
                    val input = sock.getInputStream()
                    val frame = ByteArray(320)
                    while (isActive) {
                        var off = 0
                        while (off < frame.size) {
                            val n = input.read(frame, off, frame.size - off)
                            if (n < 0) return@launch
                            off += n
                        }
                        downlink.trySend(frame.copyOf())
                    }
                }
                // 上行 ← Channel
                launch(Dispatchers.IO) {
                    val out = sock.getOutputStream()
                    for (f in uplink) {
                        out.write(f)
                        out.flush()
                    }
                }
            } catch (e: Exception) {
                toast.value = "音频连接失败：${e.message}"
            }
        }
    }

    private fun stopAudio() {
        audioJob?.cancel()
        audioJob = null
        runCatching { audioSocket?.close() }
        audioSocket = null
    }
}
