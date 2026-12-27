// Records speech and returns it as 16 kHz mono WAV, which every speech server accepts.
const RATE = 16_000;

export class Recorder {
  constructor(onLevel) { this.onLevel = onLevel; }

  async start() {
    this.stream = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true } });
    this.context = new AudioContext();
    const meter = this.context.createAnalyser();
    meter.fftSize = 512;
    this.context.createMediaStreamSource(this.stream).connect(meter);
    const samples = new Float32Array(meter.fftSize);
    const tick = () => {
      if (!this.stream) return this.onLevel(0);
      meter.getFloatTimeDomainData(samples);
      this.onLevel(Math.sqrt(samples.reduce((sum, s) => sum + s * s, 0) / samples.length) * 4);
      requestAnimationFrame(tick);
    };
    this.chunks = [];
    this.media = new MediaRecorder(this.stream);
    this.media.ondataavailable = (event) => this.chunks.push(event.data);
    this.media.start();
    tick();
  }

  release() {
    this.stream?.getTracks().forEach((track) => track.stop());
    this.context?.close();
    this.stream = this.context = null;
  }

  cancel() {
    if (this.stream) { this.media.stop(); this.release(); }
  }

  async finish() {
    const stopped = new Promise((resolve) => { this.media.onstop = resolve; });
    this.media.stop();
    await stopped;
    this.release();
    const data = await new Blob(this.chunks).arrayBuffer();
    // Decoding in a context with this rate also resamples.
    const audio = await new OfflineAudioContext(1, 1, RATE).decodeAudioData(data);
    return base64(wav(audio.getChannelData(0)));
  }
}

function wav(samples) {
  const view = new DataView(new ArrayBuffer(44 + samples.length * 2));
  const text = (at, s) => [...s].forEach((c, i) => view.setUint8(at + i, c.charCodeAt(0)));
  text(0, 'RIFF'); view.setUint32(4, 36 + samples.length * 2, true); text(8, 'WAVEfmt ');
  view.setUint32(16, 16, true); view.setUint16(20, 1, true); view.setUint16(22, 1, true);
  view.setUint32(24, RATE, true); view.setUint32(28, RATE * 2, true); view.setUint16(32, 2, true); view.setUint16(34, 16, true);
  text(36, 'data'); view.setUint32(40, samples.length * 2, true);
  samples.forEach((s, i) => view.setInt16(44 + i * 2, Math.max(-1, Math.min(1, s)) * 0x7fff, true));
  return new Uint8Array(view.buffer);
}

function base64(bytes) {
  let binary = '';
  for (let i = 0; i < bytes.length; i += 0x8000) binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(binary);
}
