// AudioBridge —— AudioTrack 播下行 PCM / AudioRecord 采上行 PCM
// 8kHz、16-bit、单声道，20ms（320 字节）一帧
package com.modemrelay.app

import android.annotation.SuppressLint
import android.media.AudioFormat
import android.media.AudioRecord
import android.media.AudioTrack
import android.media.MediaRecorder
import kotlinx.coroutines.*

class AudioBridge(
    private val scope: CoroutineScope,
    private val downlink: Channel<ByteArray>,
    private val uplink: Channel<ByteArray>,
) {
    companion object {
        const val RATE = 8000
        const val FRAME = 320 // 20ms
    }

    private var playJob: Job? = null
    private var recJob: Job? = null
    private var track: AudioTrack? = null
    private var record: AudioRecord? = null

    @SuppressLint("MissingPermission")
    fun start() {
        val minBuf = AudioTrack.getMinBufferSize(RATE, AudioFormat.CHANNEL_OUT_MONO, AudioFormat.ENCODING_PCM_16BIT)
        track = AudioTrack.Builder()
            .setAudioAttributes(
                android.media.AudioAttributes.Builder()
                    .setUsage(android.media.AudioAttributes.USAGE_VOICE_COMMUNICATION)
                    .setContentType(android.media.AudioAttributes.CONTENT_TYPE_SPEECH).build())
            .setAudioFormat(AudioFormat.Builder()
                .setSampleRate(RATE).setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                .setChannelMask(AudioFormat.CHANNEL_OUT_MONO).build())
            .setTransferMode(AudioTrack.MODE_STREAM)
            .setBufferSizeInBytes(maxOf(minBuf, FRAME * 8))
            .build()
        track!!.play()
        playJob = scope.launch(Dispatchers.IO) {
            for (frame in downlink) {
                track?.write(frame, 0, frame.size)
            }
        }

        val minRec = AudioRecord.getMinBufferSize(RATE, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        record = AudioRecord(MediaRecorder.AudioSource.VOICE_COMMUNICATION, RATE,
            AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT, maxOf(minRec, FRAME * 8))
        record!!.startRecording()
        recJob = scope.launch(Dispatchers.IO) {
            val buf = ByteArray(FRAME)
            while (isActive) {
                val n = record!!.read(buf, 0, FRAME)
                if (n > 0) uplink.trySend(buf.copyOf(n))
            }
        }
    }

    fun stop() {
        playJob?.cancel(); recJob?.cancel()
        playJob = null; recJob = null
        runCatching { track?.stop(); track?.release() }
        runCatching { record?.stop(); record?.release() }
        track = null; record = null
    }
}
