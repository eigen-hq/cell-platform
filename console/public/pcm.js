// Hands the microphone's samples to the ask box in batches, for live
// dictation (E-166). A file of its own: the console loads scripts only from
// itself.
class Pcm extends AudioWorkletProcessor {
  constructor() {
    super();
    this.buf = new Float32Array(4096);
    this.n = 0;
  }

  process(inputs) {
    const s = inputs[0]?.[0];
    if (s) {
      if (this.n + s.length > this.buf.length) {
        this.port.postMessage(this.buf.slice(0, this.n));
        this.n = 0;
      }
      this.buf.set(s, this.n);
      this.n += s.length;
    }
    return true;
  }
}

registerProcessor("pcm", Pcm);
