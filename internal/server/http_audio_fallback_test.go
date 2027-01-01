package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

func findLocalNodeBinary() string {
	if p, err := exec.LookPath("node"); err == nil && p != "" {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cand := filepath.Join(home, ".local", "bin", "node")
		if fi, sErr := os.Stat(cand); sErr == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

func TestHTTPAudioFallbackInjectionAndLibopusAssetProxyAcrossModes(t *testing.T) {
	dockerSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_, _ = io.WriteString(w, `{"State":{"Status":"running","Running":true,"ExitCode":0}}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer dockerSrv.Close()

	const (
		opusIndexBody = "export async function createDecoder(){ return { decodeFloat(){ return new Float32Array(960); }, free(){} }; }\n"
		opusGenBody   = "export default function Module(){ return Promise.resolve({}); }\n"
	)

	selkiesSrv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/index.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `<!DOCTYPE html><html><head><title>Selkies</title></head><body>SELKIES_STREAM_READY</body></html>`)
		case "/codecs/libopus-wasm/index.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, opusIndexBody)
		case "/codecs/libopus-wasm/libopus.generated.js":
			w.Header().Set("Content-Type", "application/javascript")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, opusGenBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer selkiesSrv.Close()

	var cdpHealthSrv *testpipe.Server
	cdpHealthSrv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"Browser":"Chrome/136.0","webSocketDebuggerUrl":"%s"}`, buildTestURL("ws", "://", cdpHealthSrv.HostPort, "/devtools/browser/1"))
	}))
	defer cdpHealthSrv.Close()

	routerDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case selkiesSrv.HostPort:
			return selkiesSrv.Listener.DialContext(ctx, network, addr)
		case cdpHealthSrv.HostPort:
			return cdpHealthSrv.Listener.DialContext(ctx, network, addr)
		case "/var/run/docker-proxy/docker.sock":
			return dockerSrv.Listener.DialContext(ctx, network, addr)
		default:
			return nil, fmt.Errorf("unexpected dial: %s", addr)
		}
	}

	cfg := &config.Config{
		Listen:              ":8080",
		Driver:              config.DriverSelkies,
		DockerAddr:          "unix:///var/run/docker-proxy/docker.sock",
		DockerAPIVersion:    "v1.45",
		TargetContainer:     "ange-chrome-browser",
		UpstreamAddr:        selkiesSrv.HostPort,
		CDPAddr:             cdpHealthSrv.HostPort,
		DataDir:             t.TempDir(),
		ChromePolicyDir:     t.TempDir(),
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     120 * time.Second,
		StopTimeout:         5 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     360,
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		APISecret:           strings.Repeat("H", 32),
		SessionSecret:       strings.Repeat("S", 32),
		DefaultUIMode:       config.UIModeStandard,
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	keyView, rawKey, err := st.CreateAPIKey(store.CreateKeyInput{
		Name:      "Open-Box HTTP Audio",
		Caller:    "open-box",
		Namespace: "open-box",
		Scopes:    []string{store.ScopeBrowserRead, store.ScopeBrowserLaunch, store.ScopeBrowserControl},
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	dockerCli, _ := dockerctl.NewClientWithDialer(cfg.DockerAddr, cfg.DockerAPIVersion, routerDial)
	drv, _ := driver.NewWithDialer(cfg, routerDial)
	fakeCDP := &fakeCDPInspector{}
	mgr := lifecycle.NewManager(dockerCli, drv, fakeCDP, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		IdleTimeout:     cfg.IdleTimeout,
		DisconnectGrace: cfg.DisconnectGrace,
		StopTimeout:     cfg.StopTimeout,
		WakingTimeout:   cfg.WakingTimeout,
		KeepAliveMaxMin: cfg.KeepAliveMaxMin,
		ProbeInterval:   10 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	px, _ := proxy.New(drv, proxy.Hooks{Dial: routerDial})
	srvHandler, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       fakeCDP,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srvHandler.Close()

	gw := testpipe.NewServer(srvHandler)
	defer gw.Close()
	cli := &http.Client{Transport: gw.Transport(), Timeout: 5 * time.Second}

	nowTs := strconv.FormatInt(time.Now().Unix(), 10)
	sig := signEmbedHeadersForTest(rawKey, "/_chrome", nowTs, "lan-operator")

	doEmbedGet := func(path string, acceptHTML bool) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, gw.BaseURL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", path, err)
		}
		if acceptHTML {
			req.Header.Set("Accept", "text/html")
		}
		req.Header.Set("X-AnGe-Embed-Prefix", "/_chrome")
		req.Header.Set("X-AnGe-Embed-Key-Id", keyView.ID)
		req.Header.Set("X-AnGe-Embed-Ts", nowTs)
		req.Header.Set("X-AnGe-Embed-User", "lan-operator")
		req.Header.Set("X-AnGe-Embed-Sig", sig)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(raw)
	}

	// 1. Verify BOTH Standard Mode (/_chrome/ -> GET /) and Immersive Mode (/_chrome/_s/ -> GET /_s/)
	// inject <base href="/_chrome/"> AND the complete buildAudioUnlockAndControlJS() HTTP fallback shim.
	wantAudioJS := buildAudioUnlockAndControlJS()
	for _, entryPath := range []string{"/", "/_s/"} {
		resp, htmlBody := doEmbedGet(entryPath, true)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200; body=%s", entryPath, resp.StatusCode, htmlBody)
		}
		if !strings.Contains(htmlBody, `<base href="/_chrome/">`) {
			t.Fatalf("GET %s missing <base href=\"/_chrome/\">", entryPath)
		}
		if !strings.Contains(htmlBody, wantAudioJS) {
			t.Fatalf("GET %s missing complete buildAudioUnlockAndControlJS() snippet", entryPath)
		}
		for _, token := range []string{
			`window.AudioWorkletNode`,
			`audio-frame-processor`,
			`createBufferSource`,
			`audioBufferSize`,
			`pcmPort`,
			`SELKIES_STREAM_READY`,
		} {
			if !strings.Contains(htmlBody, token) {
				t.Fatalf("GET %s missing %q", entryPath, token)
			}
		}
	}

	// 2. Verify libopus-wasm JavaScript module assets pass straight through proxy with intact JavaScript MIME types
	// and exact unmodified content (under both /codecs/... and /_s/codecs/...).
	assetCases := []struct {
		path     string
		wantMime string
		wantBody string
	}{
		{"/codecs/libopus-wasm/index.js", "text/javascript; charset=utf-8", opusIndexBody},
		{"/codecs/libopus-wasm/libopus.generated.js", "application/javascript", opusGenBody},
		{"/_s/codecs/libopus-wasm/index.js", "text/javascript; charset=utf-8", opusIndexBody},
		{"/_s/codecs/libopus-wasm/libopus.generated.js", "application/javascript", opusGenBody},
	}
	for _, tc := range assetCases {
		resp, body := doEmbedGet(tc.path, false)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, resp.StatusCode)
		}
		if gotCT := resp.Header.Get("Content-Type"); gotCT != tc.wantMime {
			t.Fatalf("GET %s Content-Type = %q, want %q", tc.path, gotCT, tc.wantMime)
		}
		if body != tc.wantBody {
			t.Fatalf("GET %s body modified:\ngot:  %q\nwant: %q", tc.path, body, tc.wantBody)
		}
	}
}

func TestHTTPAudioFallbackNodeVMSandboxLifecycle(t *testing.T) {
	nodeBin := findLocalNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not found on PATH or ~/.local/bin/node")
	}

	audioJS := buildAudioUnlockAndControlJS()

	// 1. Syntax check via node --check
	jsFile := filepath.Join(t.TempDir(), "audio_fallback.js")
	if err := os.WriteFile(jsFile, []byte(audioJS), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if out, err := exec.Command(nodeBin, "--check", jsFile).CombinedOutput(); err != nil {
		t.Fatalf("node --check failed: %v\n%s", err, string(out))
	}

	audioJSJSON, err := json.Marshal(audioJS)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	harness := `
const assert = require('assert');
const vm = require('vm');
const { MessageChannel } = require('worker_threads');

const AUDIO_JS = ` + string(audioJSJSON) + `;
const HTTP_ORIGIN = ['http:', '', 'lanhost:3036'].join('/');
const HTTPS_ORIGIN = ['https:', '', 'securehost'].join('/');

// ============================================================================
// PART 1: HTTPS Secure Context -> zero intrusion on native audioWorklet & AudioWorkletNode
// ============================================================================
{
  const nativeWorkletObj = { addModule: () => 'native-worklet-promise' };
  class NativeSecureAC {
    constructor(opts) {
      this.opts = opts;
      this.state = 'running';
      this.audioWorklet = nativeWorkletObj;
    }
    resume() { return Promise.resolve(); }
    suspend() { return Promise.resolve(); }
    addEventListener() {}
  }
  class NativeAudioWorkletNode {
    constructor(ctx, name, opts) {
      this.isNative = true;
      this.ctx = ctx;
      this.name = name;
      this.opts = opts;
    }
  }

  const httpsSandbox = {
    MessageChannel,
    Promise,
    Object,
    Array,
    Set,
    Math,
    Number,
    Error,
    TypeError,
    Float32Array,
    ArrayBuffer,
    document: { visibilityState: 'visible', addEventListener() {} },
  };
  httpsSandbox.window = {
    isSecureContext: true,
    location: { origin: HTTPS_ORIGIN },
    AudioContext: NativeSecureAC,
    AudioWorkletNode: NativeAudioWorkletNode,
    MessageChannel,
    addEventListener() {},
  };
  vm.runInNewContext(AUDIO_JS, httpsSandbox);

  assert.strictEqual(
    httpsSandbox.window.AudioWorkletNode,
    NativeAudioWorkletNode,
    'HTTPS native window.AudioWorkletNode must NOT be overwritten'
  );
  const sCtx = new httpsSandbox.window.AudioContext({ sampleRate: 48000 });
  assert.strictEqual(
    sCtx.audioWorklet,
    nativeWorkletObj,
    'HTTPS native ctx.audioWorklet must NOT be overwritten'
  );
}

// ============================================================================
// PART 2: HTTP Insecure Context (isSecureContext spoofed to true, but native
//         ctx.audioWorklet === undefined and window.AudioWorkletNode === undefined)
// ============================================================================
(async () => {
  const winListeners = {};
  const createdBuffers = [];
  const createdSources = [];
  const createdGains = [];

  class FakeGainNode {
    constructor(ctx) {
      this.isGainNode = true;
      this.ctx = ctx;
      this.gain = { value: 1 };
      this.connectedTo = [];
    }
    connect(dest) {
      this.connectedTo.push(dest);
      return dest;
    }
    disconnect() {
      this.connectedTo = [];
    }
  }

  class FakeAudioBuffer {
    constructor(numberOfChannels, length, sampleRate) {
      this.numberOfChannels = numberOfChannels;
      this.length = length;
      this.sampleRate = sampleRate;
      this.duration = length / sampleRate;
      this._planes = [];
      for (let c = 0; c < numberOfChannels; c++) {
        this._planes.push(new Float32Array(length));
      }
    }
    getChannelData(c) {
      return this._planes[c];
    }
  }

  class FakeBufferSourceNode {
    constructor(ctx) {
      this.ctx = ctx;
      this.buffer = null;
      this.connectedTo = null;
      this.startedAt = null;
      this.stopped = false;
      this.disconnected = false;
      this.onended = null;
    }
    connect(dest) {
      this.connectedTo = dest;
      return dest;
    }
    disconnect() {
      this.disconnected = true;
      this.connectedTo = null;
    }
    start(when) {
      this.startedAt = when;
    }
    stop(_when) {
      this.stopped = true;
    }
    _finishHardwarePlayback() {
      if (typeof this.onended === 'function') {
        this.onended();
      }
    }
  }

  class InsecureHTTPFakeAC {
    constructor(opts) {
      this.opts = opts;
      this.state = 'suspended';
      this.currentTime = 1.0;
      this.destination = { maxChannelCount: 2, channelCount: 2 };
      // Note: this.audioWorklet is intentionally undefined (browser HTTP behavior)!
      this._sc = [];
    }
    addEventListener(ev, fn) {
      if (ev === 'statechange') this._sc.push(fn);
    }
    _emitState() {
      this._sc.forEach((fn) => fn());
    }
    resume() {
      this.state = 'running';
      this._emitState();
      return Promise.resolve();
    }
    suspend() {
      this.state = 'suspended';
      this._emitState();
      return Promise.resolve();
    }
    close() {
      this.state = 'closed';
      this._emitState();
      return Promise.resolve();
    }
    createGain() {
      const g = new FakeGainNode(this);
      createdGains.push(g);
      return g;
    }
    createBuffer(channels, frames, sampleRate) {
      const b = new FakeAudioBuffer(channels, frames, sampleRate);
      createdBuffers.push(b);
      return b;
    }
    createBufferSource() {
      const s = new FakeBufferSourceNode(this);
      createdSources.push(s);
      return s;
    }
  }

  const httpSandbox = {
    MessageChannel,
    document: { visibilityState: 'visible', addEventListener() {} },
  };
  httpSandbox.window = {
    // server.go spoofs window.isSecureContext -> true before buildAudioUnlockAndControlJS runs!
    isSecureContext: true,
    location: { origin: HTTP_ORIGIN },
    AudioContext: InsecureHTTPFakeAC,
    // window.AudioWorkletNode is intentionally undefined!
    MessageChannel,
    addEventListener(ev, fn) {
      (winListeners[ev] = winListeners[ev] || []).push(fn);
    },
  };

  vm.runInNewContext(AUDIO_JS, httpSandbox);

  assert.strictEqual(
    typeof httpSandbox.window.AudioWorkletNode,
    'function',
    'HTTP fallback must define window.AudioWorkletNode even when window.isSecureContext is spoofed to true'
  );

  // 1) Construct AudioContext -> auto-attaches ctx.audioWorklet.addModule() returning resolved Promise
  const ctx = new httpSandbox.window.AudioContext({ sampleRate: 48000 });
  assert.strictEqual(ctx.state, 'running');
  assert.strictEqual(ctx.opts.latencyHint, 'interactive');
  assert.ok(ctx.audioWorklet && typeof ctx.audioWorklet.addModule === 'function', 'ctx.audioWorklet.addModule must exist');
  const addModRes = ctx.audioWorklet.addModule('blob:' + HTTP_ORIGIN + '/fake-worklet');
  assert.ok(addModRes && typeof addModRes.then === 'function', 'addModule must return a Promise');
  await addModRes;

  // 2) Non-'audio-frame-processor' worklet names MUST throw an explicit Error (never swallow unsupported worklets)
  assert.throws(
    () => new httpSandbox.window.AudioWorkletNode(ctx, 'mic-worklet-processor', {}),
    /audio-frame-processor/,
    'unsupported worklet processor name must throw'
  );

  // 3) Construct 'audio-frame-processor' -> returns real GainNode with .port MessagePort
  const workletNode = new httpSandbox.window.AudioWorkletNode(ctx, 'audio-frame-processor', {
    numberOfOutputs: 1,
    outputChannelCount: [2],
    processorOptions: { channels: 2 },
  });
  assert.strictEqual(workletNode.isGainNode, true, 'must return real GainNode instance');
  assert.ok(workletNode.port && typeof workletNode.port.postMessage === 'function', 'workletNode.port must be a MessagePort');

  // Wire downstream volume GainNode -> destination exactly like selkies-core.js
  const volumeGain = ctx.createGain();
  workletNode.connect(volumeGain);
  volumeGain.connect(ctx.destination);
  assert.strictEqual(workletNode.connectedTo[0], volumeGain);

  // Ask for stats through the PCM port itself to put the request behind
  // all preceding packets in the same FIFO, regardless of host load.
  const requestStats = (port) => new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('audioBufferSize timed out')), 5000);
    workletNode.port.onmessage = (ev) => {
      if (!ev.data || ev.data.type !== 'audioBufferSize') return;
      clearTimeout(timer);
      resolve(ev.data);
    };
    port.postMessage({ type: 'getBufferSize' });
  });
  const waitForSource = async (count) => {
    const end = Date.now() + 5000;
    while (createdSources.length < count && Date.now() < end) {
      await new Promise((resolve) => setTimeout(resolve, 5));
    }
    assert.strictEqual(createdSources.length, count, 'scheduled audio source count');
  };

  // 4) Hand over direct pcmPort via MessageChannel (exact Selkies Ce() flow)
  const pcmChan = new MessageChannel();
  workletNode.port.postMessage({ type: 'pcmPort', port: pcmChan.port1 }, [pcmChan.port1]);

  // Send 10ms 48kHz 2ch Float32 interleaved PCM (480 frames * 2 channels = 960 floats)
  const makeStereoFrame = (frames, leftVal, rightVal) => {
    const arr = new Float32Array(frames * 2);
    for (let i = 0; i < frames; i++) {
      arr[i * 2] = leftVal;
      arr[i * 2 + 1] = rightVal;
    }
    return arr;
  };
  const pcm1 = makeStereoFrame(480, 0.5, -0.25);
  pcmChan.port2.postMessage({ audioData: pcm1.buffer }, [pcm1.buffer]);
  await waitForSource(1);

  assert.strictEqual(createdBuffers.length, 1, 'expected createBuffer called once');
  assert.strictEqual(createdBuffers[0].numberOfChannels, 2);
  assert.strictEqual(createdBuffers[0].length, 480);
  assert.strictEqual(createdBuffers[0].sampleRate, 48000);

  // Verify 2ms (96-frame) linear priming fade-in on frames 0..95 and exact values on frames 96..479
  const ch0 = createdBuffers[0].getChannelData(0);
  const ch1 = createdBuffers[0].getChannelData(1);
  assert.ok(Math.abs(ch0[0]) < Math.abs(ch0[95]) && Math.abs(ch0[95]) < 0.5, 'priming frame must fade in over 96 samples');
  assert.ok(Math.abs(ch0[96] - 0.5) < 1e-6, 'post-fade ch0 sample must equal 0.5');
  assert.ok(Math.abs(ch1[96] - (-0.25)) < 1e-6, 'post-fade ch1 sample must equal -0.25');

  assert.strictEqual(createdSources.length, 1, 'expected createBufferSource called once');
  assert.strictEqual(createdSources[0].connectedTo, workletNode);
  // At ctx.currentTime = 1.0, priming schedules at 1.0 + 0.035 = 1.035s
  assert.ok(Math.abs(createdSources[0].startedAt - 1.035) < 1e-6, 'expected 35ms priming start at 1.035, got ' + createdSources[0].startedAt);

  // Send a second 10ms packet as a non-zero-offset Uint8Array view to verify ArrayBufferView support & seamless back-to-back stitching
  const padded = new ArrayBuffer(12 + 960 * 4);
  const subFloats = new Float32Array(padded, 12, 960);
  subFloats.set(makeStereoFrame(480, 0.4, -0.4));
  const unalignedView = new Uint8Array(padded, 12, 960 * 4);
  pcmChan.port2.postMessage({ audioData: unalignedView });
  await waitForSource(2);

  assert.strictEqual(createdSources.length, 2, 'expected second source scheduled from ArrayBufferView');
  assert.ok(Math.abs(createdSources[1].startedAt - 1.045) < 1e-6, 'second packet must stitch seamlessly at 1.045s');
  // Second packet is NOT priming -> frame 0 has full amplitude 0.4
  assert.ok(Math.abs(createdBuffers[1].getChannelData(0)[0] - 0.4) < 1e-6);

  // 5) Query getBufferSize -> replies audioBufferSize with size=2, durationMs > 0 (~55ms), level > 0
  const stats = await requestStats(workletNode.port);
  assert.strictEqual(stats.size, 2);
  assert.ok(stats.durationMs > 50 && stats.durationMs < 60, 'expected ~55ms durationMs, got ' + stats.durationMs);
  assert.strictEqual(stats.underrunSamples, 0);
  assert.strictEqual(stats.droppedOldest, 0);
  assert.ok(stats.level > 0.3, 'expected positive RMS level, got ' + stats.level);

  // Simulate first source finishing on hardware audio thread -> size decrements cleanly
  createdSources[0]._finishHardwarePlayback();
  assert.strictEqual(createdSources[0].disconnected, true);

  // 6) Verify >250ms high-water anti-backlog guard increments droppedOldest
  for (let k = 0; k < 30; k++) {
    const pkt = makeStereoFrame(480, 0.2, 0.2);
    pcmChan.port2.postMessage({ audioData: pkt.buffer }, [pkt.buffer]);
  }
  const afterFloodStats = await requestStats(pcmChan.port2);
  assert.ok(afterFloodStats.droppedOldest > 0, 'expected high-water backlog >250ms to drop packets and increment droppedOldest');
  assert.ok(afterFloodStats.durationMs <= 265, 'expected durationMs capped near 250ms ceiling, got ' + afterFloodStats.durationMs);

  // 7) Verify ange-audio-control: suspend immediately stops all active sources at 0ms and drops incoming packets
  const sourcesBeforeSuspend = createdSources.length;
  (winListeners.message || []).forEach((fn) =>
    fn({ origin: HTTP_ORIGIN, data: { type: 'ange-audio-control', action: 'suspend' } })
  );
  assert.strictEqual(ctx.state, 'suspended');
  for (let i = 1; i < sourcesBeforeSuspend; i++) {
    assert.strictEqual(createdSources[i].stopped, true, 'source ' + i + ' must be stopped at 0ms on suspend');
    assert.strictEqual(createdSources[i].disconnected, true, 'source ' + i + ' must be disconnected on suspend');
  }

  // Send packet while suspended -> must be dropped without creating any new AudioBufferSourceNode
  const droppedWhileMuted = makeStereoFrame(480, 0.5, 0.5);
  pcmChan.port2.postMessage({ audioData: droppedWhileMuted.buffer }, [droppedWhileMuted.buffer]);
  const suspendedStats = await requestStats(pcmChan.port2);
  assert.strictEqual(createdSources.length, sourcesBeforeSuspend, 'must reject incoming packets while suspended');
  assert.strictEqual(suspendedStats.size, 0);
  assert.strictEqual(suspendedStats.durationMs, 0);

  // 8) Verify ange-audio-control: resume restores running state and schedules new packets cleanly
  ctx.currentTime = 5.0;
  (winListeners.message || []).forEach((fn) =>
    fn({ origin: HTTP_ORIGIN, data: { type: 'ange-audio-control', action: 'resume' } })
  );
  assert.strictEqual(ctx.state, 'running');

  const resumedPkt = makeStereoFrame(480, 0.6, -0.6);
  pcmChan.port2.postMessage({ audioData: resumedPkt.buffer }, [resumedPkt.buffer]);
  await waitForSource(sourcesBeforeSuspend + 1);
  assert.strictEqual(createdSources.length, sourcesBeforeSuspend + 1, 'must resume scheduling after ange-audio-control: resume');
  const resumedSrc = createdSources[createdSources.length - 1];
  assert.ok(Math.abs(resumedSrc.startedAt - 5.035) < 1e-6, 'expected fresh 35ms priming at 5.035 after resume, got ' + resumedSrc.startedAt);

  // 9) Closing AudioContext stops active sources and closes ports cleanly
  await ctx.close();
  assert.strictEqual(resumedSrc.stopped, true);
  workletNode.port.close();
  pcmChan.port2.close();
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", harness)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Node VM HTTP AudioWorklet fallback test failed: %v\n%s", err, string(out))
	}
}
