// CallAudio.swift —— AVAudioEngine 麦克风上行 / AVAudioPlayerNode 播下行
// 8kHz、16-bit、单声道
import AVFoundation

final class CallAudio {
    static let shared = CallAudio()

    private let engine = AVAudioEngine()
    private let player = AVAudioPlayerNode()
    private var format: AVAudioFormat?
    private var started = false

    func start(downlink: @escaping (Data) -> Void) {
        guard !started else { return }
        started = true
        guard let format = AVAudioFormat(commonFormat: .pcmFormatFloat32,
                                         sampleRate: 8000, channels: 1, interleaved: false) else { return }
        self.format = format

        // 播放下行
        engine.attach(player)
        engine.connect(player, to: engine.mainMixerNode, format: format)

        // 采集上行：输入 tap → Int16 PCM → RelayConnection.sendUplink
        let input = engine.inputNode
        input.installTap(onBus: 0, bufferSize: 320, format: input.inputFormat(forBus: 0)) { [weak self] buffer, _ in
            guard let self, let src = buffer.floatChannelData?[0] else { return }
            let frames = Int(buffer.frameLength)
            var pcm = Data(capacity: frames * 2)
            for i in 0..<frames {
                var v = Int16(max(-32768, min(32767, Int32(src[i] * 32767))))
                withUnsafeBytes(of: &v) { pcm.append(contentsOf: $0) }
            }
            RelayConnection.shared.sendUplink(pcm)
        }

        do {
            try AVAudioSession.sharedInstance().setCategory(.playAndRecord, mode: .voiceChat, options: [.defaultToSpeaker])
            try AVAudioSession.sharedInstance().setActive(true)
            try engine.start()
            player.play()
        } catch {
            print("音频启动失败: \(error)")
        }
    }

    // 下行 PCM（Int16 LE）入队播放
    func enqueue(_ data: Data) {
        guard let format else { return }
        let frames = data.count / 2
        guard frames > 0, let buf = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: AVAudioFrameCount(frames)) else { return }
        buf.frameLength = AVAudioFrameCount(frames)
        let ch = buf.floatChannelData![0]
        data.withUnsafeBytes { (raw: UnsafeRawBufferPointer) in
            for i in 0..<frames {
                let lo = UInt16(raw[i * 2]); let hi = UInt16(raw[i * 2 + 1])
                let v = Int16(bitPattern: (hi << 8) | lo)
                ch[i] = Float(v) / 32768.0
            }
        }
        player.scheduleBuffer(buf)
    }

    func stop() {
        guard started else { return }
        started = false
        engine.inputNode.removeTap(onBus: 0)
        player.stop()
        engine.stop()
        try? AVAudioSession.sharedInstance().setActive(false)
    }
}
