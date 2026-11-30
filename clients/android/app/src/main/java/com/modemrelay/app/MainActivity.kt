// MainActivity —— Compose UI：设置 / 状态 / 短信 / 通话
package com.modemrelay.app

import android.Manifest
import android.content.pm.PackageManager
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.content.ContextCompat
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob

class MainActivity : ComponentActivity() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)
    private lateinit var client: RelayClient
    private lateinit var audio: AudioBridge

    private val micPermission = registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        if (granted) audio.start()
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        client = RelayClient(scope)
        audio = AudioBridge(scope, client.downlink, client.uplink)

        // 通话激活时启动音频
        scope.launch {
            client.callState.collect { (st, _) ->
                if (st == "active" && client.voiceCap.value) {
                    if (ContextCompat.checkSelfPermission(this@MainActivity, Manifest.permission.RECORD_AUDIO)
                        == PackageManager.PERMISSION_GRANTED) {
                        audio.start()
                    } else {
                        micPermission.launch(Manifest.permission.RECORD_AUDIO)
                    }
                }
                if (st == "ended") audio.stop()
            }
        }

        setContent { App() }
    }

    @OptIn(ExperimentalMaterial3Api::class)
    @Composable
    private fun App() {
        val connected by client.connected.collectAsStateWithLifecycle()
        val status by client.status.collectAsStateWithLifecycle()
        val smsList by client.smsList.collectAsStateWithLifecycle()
        val (callSt, callNum) by client.callState.collectAsStateWithLifecycle()
        val toastMsg by client.toast.collectAsStateWithLifecycle()
        val voiceCap by client.voiceCap.collectAsStateWithLifecycle()

        var tab by remember { mutableIntStateOf(0) }
        var server by remember { mutableStateOf(prefs().getString("server", "") ?: "") }
        var token by remember { mutableStateOf(prefs().getString("token", "") ?: "") }

        LaunchedEffect(toastMsg) {
            if (toastMsg.isNotBlank()) {
                android.widget.Toast.makeText(this@MainActivity, toastMsg, android.widget.Toast.LENGTH_SHORT).show()
                client.toast.value = ""
            }
        }

        MaterialTheme(colorScheme = darkColorScheme()) {
            Column(Modifier.fillMaxSize().padding(14.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Box(Modifier.size(9.dp).then(Modifier)) {
                        androidx.compose.foundation.CircleShape
                    }
                    Text(if (connected) "ModemRelay · 已连接" else "ModemRelay · 未连接",
                        fontSize = 18.sp, modifier = Modifier.weight(1f))
                }
                Spacer(Modifier.height(12.dp))

                if (!connected) {
                    Card {
                        Column(Modifier.padding(14.dp)) {
                            Text("连接设置", fontSize = 13.sp)
                            Spacer(Modifier.height(8.dp))
                            OutlinedTextField(server, { server = it }, label = { Text("云端地址 host:port") },
                                modifier = Modifier.fillMaxWidth())
                            OutlinedTextField(token, { token = it }, label = { Text("Token") },
                                modifier = Modifier.fillMaxWidth())
                            Spacer(Modifier.height(10.dp))
                            Button(onClick = {
                                prefs().edit().putString("server", server).putString("token", token).apply()
                                client.connect(server.trim(), token.trim())
                            }) { Text("连接") }
                        }
                    }
                } else {
                    TabRow(selectedTabIndex = tab) {
                        listOf("状态", "短信", "通话").forEachIndexed { i, t ->
                            Tab(selected = tab == i, onClick = { tab = i }, text = { Text(t) })
                        }
                    }
                    Spacer(Modifier.height(10.dp))
                    when (tab) {
                        0 -> StatusTab(status, client)
                        1 -> SmsTab(smsList, client)
                        2 -> CallTab(callSt, callNum, voiceCap, client)
                    }
                }
            }
        }
    }

    @Composable
    private fun StatusTab(s: Status, client: RelayClient) {
        Column {
            Text("信号 ${s.signal}/31    网络 ${s.net}    运营商 ${s.operator}")
            Text("本机号 ${s.number}")
            Spacer(Modifier.height(10.dp))
            Button(onClick = { client.refreshStatus() }) { Text("刷新状态") }
        }
    }

    @Composable
    private fun SmsTab(list: List<SmsItem>, client: RelayClient) {
        var to by remember { mutableStateOf("") }
        var text by remember { mutableStateOf("") }
        Column {
            Button(onClick = { client.refreshSms() }) { Text("刷新列表") }
            Spacer(Modifier.height(8.dp))
            OutlinedTextField(to, { to = it }, label = { Text("收件人") }, modifier = Modifier.fillMaxWidth())
            OutlinedTextField(text, { text = it }, label = { Text("内容") }, modifier = Modifier.fillMaxWidth())
            Button(onClick = { client.sendSms(to.trim(), text); text = "" }) { Text("发送") }
            Spacer(Modifier.height(10.dp))
            LazyColumn(Modifier.weight(1f)) {
                items(list, key = { it.id }) { it ->
                    Column(Modifier.padding(vertical = 6.dp)) {
                        Text(it.from + if (it.unread) " ●" else "", color = MaterialTheme.colorScheme.primary, fontSize = 13.sp)
                        Text(it.text, fontSize = 14.sp)
                        Row {
                            Text(it.time, fontSize = 11.sp, color = MaterialTheme.colorScheme.outline)
                            Spacer(Modifier.weight(1f))
                            TextButton(onClick = { client.delSms(it.id) }) { Text("删除", fontSize = 11.sp) }
                        }
                    }
                    HorizontalDivider()
                }
            }
        }
    }

    @Composable
    private fun CallTab(st: String, number: String, voiceCap: Boolean, client: RelayClient) {
        var num by remember { mutableStateOf("") }
        val names = mapOf("dialing" to "拨号中", "ringing" to "对方振铃", "incoming" to "来电", "active" to "通话中", "ended" to "已挂断")
        Column {
            OutlinedTextField(num, { num = it }, label = { Text("号码") }, modifier = Modifier.fillMaxWidth())
            Row(Modifier.padding(top = 10.dp)) {
                Button(onClick = { client.dial(num.trim()) }) { Text("拨号") }
                Spacer(Modifier.width(10.dp))
                if (st == "incoming") Button(onClick = { client.answer() }) { Text("接听") }
                if (st !in listOf("", "ended")) {
                    Spacer(Modifier.width(10.dp))
                    Button(onClick = { client.hangup() }, colors = ButtonDefaults.buttonColors(
                        containerColor = MaterialTheme.colorScheme.error)) { Text("挂断") }
                }
            }
            Text((names[st] ?: st) + if (number.isNotBlank()) " · $number" else "",
                color = MaterialTheme.colorScheme.tertiary, modifier = Modifier.padding(top = 10.dp))
            Text(if (voiceCap) "语音通道可用" else "本模块未配置语音桥，仅信令",
                fontSize = 12.sp, color = MaterialTheme.colorScheme.outline)
        }
    }

    private fun prefs() = getSharedPreferences("modemrelay", MODE_PRIVATE)
}
