package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ange-chrome/internal/store"
)

const (
	cursorMapFileName         = ".ange-cursor-map.json"
	maxCursorMapFileBytes     = 2 * 1024 * 1024
	maxCursorMapCacheEntries  = 64
	emptyCursorMapFallbackRaw = `{"v":1,"map":{}}`
	emptyCursorMapETag        = `"empty-v1"`
)

type cachedCursorMapEntry struct {
	modTime time.Time
	size    int64
	etag    string
	rawJSON []byte
}

func (s *Server) handleShellCursorMap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	claims, err := s.verifyBrowserSession(w, r)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "session_required"})
		return
	}

	var wsID store.WorkspaceIdentity
	if rt, rtErr := s.runtimeForSession(claims); rtErr == nil && rt != nil {
		wsID = rt.id
	} else {
		wsID = store.StandaloneWorkspace()
	}

	rawJSON, etag := s.loadWorkspaceCursorMapJSON(wsID)

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("ETag", etag)

	if etagMatchesHeader(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(rawJSON)
	}
}

func etagMatchesHeader(ifNoneMatch, targetETag string) bool {
	ifNoneMatch = strings.TrimSpace(ifNoneMatch)
	if ifNoneMatch == "" || targetETag == "" {
		return false
	}
	if ifNoneMatch == "*" {
		return true
	}
	for _, part := range strings.Split(ifNoneMatch, ",") {
		cand := strings.TrimSpace(part)
		cand = strings.TrimPrefix(cand, "W/")
		if cand == targetETag {
			return true
		}
	}
	return false
}

func (s *Server) cursorMapCandidateBaseDirs() []string {
	seen := make(map[string]struct{}, 5)
	out := make([]string, 0, 5)
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		clean := filepath.Clean(trimmed)
		if clean == "." || clean == "" {
			return
		}
		if _, exists := seen[clean]; !exists {
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
	}

	if s.cfg != nil {
		add(s.cfg.HostDataDir)
	}
	if s.pool != nil {
		add(s.pool.HostDataDir())
	}
	if s.cfg != nil {
		add(s.cfg.DataDir)
		if cleanData := filepath.Clean(strings.TrimSpace(s.cfg.DataDir)); filepath.Base(cleanData) == "gateway" {
			add(filepath.Dir(cleanData))
		}
	}
	add("/host-data")
	return out
}

func (s *Server) loadWorkspaceCursorMapJSON(wsID store.WorkspaceIdentity) ([]byte, string) {
	bases := s.cursorMapCandidateBaseDirs()

	// 1. Prefer the authenticated workspace's own config/.ange-cursor-map.json.
	seenFiles := make(map[string]struct{}, 16)
	tryPath := func(p string) ([]byte, string, bool) {
		clean := filepath.Clean(p)
		if _, dup := seenFiles[clean]; dup {
			return nil, "", false
		}
		seenFiles[clean] = struct{}{}
		return s.readAndCacheCursorMapFile(clean)
	}

	for _, base := range bases {
		if wsID.Slug != "" {
			if raw, etag, ok := tryPath(filepath.Join(base, "users", wsID.Slug, "config", cursorMapFileName)); ok {
				return raw, etag
			}
		}
		if cfgDir := store.HostConfigDir(base, wsID); cfgDir != "" {
			if raw, etag, ok := tryPath(filepath.Join(cfgDir, cursorMapFileName)); ok {
				return raw, etag
			}
		}
		if raw, etag, ok := tryPath(filepath.Join(base, cursorMapFileName)); ok {
			return raw, etag
		}
	}

	// 2. Fall back to any sibling workspace's .ange-cursor-map.json (all containers from the same image share Xcursor bitmaps).
	for _, base := range bases {
		usersDir := filepath.Join(base, "users")
		entries, err := os.ReadDir(usersDir)
		if err == nil && len(entries) > 0 {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				if e.IsDir() {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			for _, name := range names {
				if raw, etag, ok := tryPath(filepath.Join(usersDir, name, "config", cursorMapFileName)); ok {
					return raw, etag
				}
			}
		}
		if raw, etag, ok := tryPath(filepath.Join(base, "browser-config", cursorMapFileName)); ok {
			return raw, etag
		}
	}

	return []byte(emptyCursorMapFallbackRaw), emptyCursorMapETag
}

func (s *Server) readAndCacheCursorMapFile(cleanPath string) ([]byte, string, bool) {
	st, err := os.Stat(cleanPath)
	if err != nil || st.IsDir() || st.Size() <= 0 || st.Size() > maxCursorMapFileBytes {
		return nil, "", false
	}

	s.cursorMapMu.Lock()
	if entry, ok := s.cursorMapCache[cleanPath]; ok && entry.modTime.Equal(st.ModTime()) && entry.size == st.Size() {
		s.cursorMapMu.Unlock()
		return entry.rawJSON, entry.etag, true
	}
	s.cursorMapMu.Unlock()

	f, err := os.Open(cleanPath)
	if err != nil {
		return nil, "", false
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxCursorMapFileBytes+1))
	_ = f.Close()
	if readErr != nil || len(raw) == 0 || len(raw) > maxCursorMapFileBytes {
		return nil, "", false
	}
	raw = bytes.TrimSpace(raw)

	var doc struct {
		V   int               `json:"v"`
		Map map[string]string `json:"map"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Map == nil {
		return nil, "", false
	}

	sum := sha256.Sum256(raw)
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`

	cp := append([]byte(nil), raw...)
	s.cursorMapMu.Lock()
	if s.cursorMapCache == nil {
		s.cursorMapCache = make(map[string]cachedCursorMapEntry)
	}
	if len(s.cursorMapCache) >= maxCursorMapCacheEntries {
		for k := range s.cursorMapCache {
			delete(s.cursorMapCache, k)
			if len(s.cursorMapCache) < maxCursorMapCacheEntries {
				break
			}
		}
	}
	s.cursorMapCache[cleanPath] = cachedCursorMapEntry{
		modTime: st.ModTime(),
		size:    st.Size(),
		etag:    etag,
		rawJSON: cp,
	}
	s.cursorMapMu.Unlock()
	return cp, etag, true
}

// buildAudioUnlockAndControlJS wraps window.AudioContext / window.webkitAudioContext at earliest <head> execution
// to default latencyHint:'interactive', silently auto-resume on construction, capture-phase passive user gestures,
// and foreground lifecycle events (visibilitychange/focus/pageshow) without showing any UI pill or blocking input,
// while obeying same-origin postMessage({type:'ange-audio-control', action:'suspend'|'resume'|'unlock'}) from shell.html.
// In plain HTTP insecure contexts where browsers hide [SecureContext] AudioWorklet / AudioWorkletNode APIs, it also
// provides a zero-dependency feature-detected AudioBufferSourceNode playback fallback for Selkies' 'audio-frame-processor'.
func buildAudioUnlockAndControlJS() string {
	return `try{(function(){` +
		`var agAudioContexts=[];` +
		`var agAudioMutedByShell=false;` +
		`var flushCtxWorklets=function(c){` +
		`if(!c||!Array.isArray(c.__angeWorkletFlushes))return;` +
		`for(var fi=0;fi<c.__angeWorkletFlushes.length;fi++){` +
		`try{c.__angeWorkletFlushes[fi]();}catch(e){}` +
		`}` +
		`};` +
		`var registerCtxWorkletFlush=function(c,fn){` +
		`if(!c||typeof fn!=='function')return;` +
		`if(!Array.isArray(c.__angeWorkletFlushes)){` +
		`var arr=[];` +
		`try{Object.defineProperty(c,'__angeWorkletFlushes',{value:arr,configurable:true});}catch(e){try{c.__angeWorkletFlushes=arr;}catch(e2){return;}}` +
		`}` +
		`c.__angeWorkletFlushes.push(fn);` +
		`};` +
		`var pruneAudioContexts=function(){` +
		`for(var i=agAudioContexts.length-1;i>=0;i--){` +
		`var c=agAudioContexts[i];` +
		`if(!c||c.state==='closed'){agAudioContexts.splice(i,1);}` +
		`}` +
		`};` +
		`var rawResumeContext=function(c){` +
		`if(!c||c.state!=='suspended')return null;` +
		`var fn=c.__angeOrigResume||c.resume;` +
		`if(typeof fn!=='function')return null;` +
		`try{var p=fn.call(c);if(p&&typeof p.catch==='function')p.catch(function(){});return p;}catch(e){return null;}` +
		`};` +
		`var resumeTrackedContexts=function(){` +
		`if(agAudioMutedByShell)return;` +
		`pruneAudioContexts();` +
		`for(var i=0;i<agAudioContexts.length;i++){` +
		`var c=agAudioContexts[i];` +
		`if(c&&c.state==='suspended'){rawResumeContext(c);}` +
		`}` +
		`};` +
		`var suspendTrackedContexts=function(){` +
		`pruneAudioContexts();` +
		`for(var i=0;i<agAudioContexts.length;i++){` +
		`var c=agAudioContexts[i];` +
		`if(!c)continue;` +
		`flushCtxWorklets(c);` +
		`if(c.state==='running'){` +
		`try{var p=c.suspend();if(p&&typeof p.catch==='function')p.catch(function(){});}catch(e){}` +
		`}` +
		`}` +
		`};` +
		`var wrapAC=function(name){` +
		`var Orig=window[name];` +
		`if(typeof Orig!=='function'||Orig.__angeAudioWrapped)return;` +
		`var Wrapped=function(opts){` +
		`var hasArg=arguments.length>0;` +
		`var ctx;` +
		`if(!hasArg||opts===undefined||opts===null){` +
		`try{ctx=new Orig({latencyHint:'interactive'});}catch(e){ctx=new Orig();}` +
		`}else if(typeof opts==='object'&&opts.latencyHint===undefined){` +
		`try{ctx=new Orig(Object.assign({latencyHint:'interactive'},opts));}catch(e){ctx=new Orig(opts);}` +
		`}else{` +
		`ctx=new Orig(opts);` +
		`}` +
		`if(ctx&&!ctx.audioWorklet){` +
		`var awShim={addModule:function(){return Promise.resolve();}};` +
		`try{Object.defineProperty(ctx,'audioWorklet',{value:awShim,configurable:true,enumerable:true});}catch(e){try{ctx.audioWorklet=awShim;}catch(e2){}}` +
		`}` +
		`pruneAudioContexts();` +
		`agAudioContexts.push(ctx);` +
		`var origResume=(ctx&&typeof ctx.resume==='function')?ctx.resume.bind(ctx):null;` +
		`if(origResume){` +
		`try{Object.defineProperty(ctx,'__angeOrigResume',{value:origResume,configurable:true});}catch(e){try{ctx.__angeOrigResume=origResume;}catch(e2){}}` +
		`var guardedResume=function(){` +
		`if(agAudioMutedByShell){return Promise.resolve();}` +
		`return origResume();` +
		`};` +
		`try{Object.defineProperty(ctx,'resume',{value:guardedResume,writable:true,configurable:true});}catch(e){try{ctx.resume=guardedResume;}catch(e2){}}` +
		`}` +
		`if(ctx&&typeof ctx.addEventListener==='function'){` +
		`ctx.addEventListener('statechange',function(){` +
		`if(!ctx||ctx.state==='closed'){flushCtxWorklets(ctx);pruneAudioContexts();return;}` +
		`if(agAudioMutedByShell&&ctx.state==='running'){` +
		`flushCtxWorklets(ctx);` +
		`try{var sp=ctx.suspend();if(sp&&typeof sp.catch==='function')sp.catch(function(){});}catch(e){}` +
		`}` +
		`});` +
		`}` +
		`if(agAudioMutedByShell){` +
		`flushCtxWorklets(ctx);` +
		`try{var sp0=ctx.suspend();if(sp0&&typeof sp0.catch==='function')sp0.catch(function(){});}catch(e){}` +
		`}else if(typeof document==='undefined'||document.visibilityState!=='hidden'){` +
		`rawResumeContext(ctx);` +
		`}` +
		`return ctx;` +
		`};` +
		`Wrapped.prototype=Orig.prototype;` +
		`try{Object.setPrototypeOf(Wrapped,Orig);}catch(e){}` +
		`Wrapped.__angeAudioWrapped=true;` +
		`window[name]=Wrapped;` +
		`};` +
		`wrapAC('AudioContext');` +
		`wrapAC('webkitAudioContext');` +
		`if(typeof window.AudioWorkletNode==='undefined'){` +
		`var toFloat32PCM=function(buf){` +
		`if(!buf)return null;` +
		`if(Object.prototype.toString.call(buf)==='[object Float32Array]')return buf;` +
		`if(buf.buffer&&typeof buf.byteOffset==='number'&&typeof buf.byteLength==='number'){` +
		`var viewFloats=Math.floor(buf.byteLength/4);` +
		`if(!(viewFloats>0))return null;` +
		`if(buf.byteOffset%4===0){return new Float32Array(buf.buffer,buf.byteOffset,viewFloats);}` +
		`var copyAb=buf.buffer.slice(buf.byteOffset,buf.byteOffset+viewFloats*4);` +
		`return new Float32Array(copyAb);` +
		`}` +
		`if(typeof buf.byteLength==='number'){` +
		`var abFloats=Math.floor(buf.byteLength/4);` +
		`if(!(abFloats>0))return null;` +
		`return new Float32Array(buf,0,abFloats);` +
		`}` +
		`return null;` +
		`};` +
		`var AudioWorkletNodePolyfill=function(ctx,name,options){` +
		`if(name!=='audio-frame-processor'){` +
		`throw new Error('HTTP AudioWorkletNode fallback only supports audio-frame-processor');` +
		`}` +
		`if(!ctx||typeof ctx.createGain!=='function'){` +
		`throw new TypeError('HTTP AudioWorkletNode fallback requires a valid AudioContext');` +
		`}` +
		`var rawCh=(options&&options.processorOptions&&options.processorOptions.channels)||(options&&options.outputChannelCount&&options.outputChannelCount[0])||2;` +
		`var channels=Number(rawCh);` +
		`if(!(channels>=1)){channels=2;}` +
		`channels=Math.max(1,Math.min(8,Math.floor(channels)));` +
		`var outNode=ctx.createGain();` +
		`var MC=(typeof MessageChannel==='function')?MessageChannel:(window&&window.MessageChannel);` +
		`var ch=new MC();` +
		`try{Object.defineProperty(outNode,'port',{value:ch.port1,configurable:true,enumerable:true});}catch(e){outNode.port=ch.port1;}` +
		`var SAMPLE_RATE=48000;` +
		`var nextTime=0;` +
		`var scheduled=0;` +
		`var droppedOldest=0;` +
		`var levelAcc=0;` +
		`var levelCount=0;` +
		`var pcmPort=null;` +
		`var closed=false;` +
		`var activeSources=new Set();` +
		`var stopActiveSources=function(){` +
		`activeSources.forEach(function(s){` +
		`try{s.onended=null;}catch(e){}` +
		`try{s.stop(0);}catch(e){try{s.stop();}catch(e2){}}` +
		`try{s.disconnect();}catch(e){}` +
		`});` +
		`activeSources.clear();` +
		`scheduled=0;` +
		`nextTime=0;` +
		`};` +
		`var closePcmPort=function(){` +
		`if(pcmPort){` +
		`try{pcmPort.onmessage=null;}catch(e){}` +
		`try{if(typeof pcmPort.close==='function')pcmPort.close();}catch(e){}` +
		`pcmPort=null;` +
		`}` +
		`};` +
		`var teardown=function(){` +
		`if(closed)return;` +
		`closed=true;` +
		`stopActiveSources();` +
		`closePcmPort();` +
		`try{ch.port2.onmessage=null;}catch(e){}` +
		`try{if(typeof ch.port2.close==='function')ch.port2.close();}catch(e){}` +
		`};` +
		`registerCtxWorkletFlush(ctx,stopActiveSources);` +
		`if(agAudioContexts.indexOf(ctx)===-1){agAudioContexts.push(ctx);}` +
		`var enqueue=function(buf,isQuiet){` +
		`void isQuiet;` +
		`if(closed||!ctx||ctx.state!=='running'||agAudioMutedByShell){` +
		`nextTime=0;` +
		`return;` +
		`}` +
		`var pcm=toFloat32PCM(buf);` +
		`if(!pcm||!(pcm.length>0))return;` +
		`var frames=Math.floor(pcm.length/channels);` +
		`if(!(frames>0))return;` +
		`var now=Number(ctx.currentTime)||0;` +
		`var wasPriming=(nextTime<now+0.004);` +
		`if(wasPriming){` +
		`nextTime=now+0.035;` +
		`}else if(nextTime-now>0.25){` +
		`droppedOldest++;` +
		`return;` +
		`}` +
		`var ab=ctx.createBuffer(channels,frames,SAMPLE_RATE);` +
		`var fadeFrames=wasPriming?Math.min(frames,96):0;` +
		`for(var c=0;c<channels;c++){` +
		`var dst=ab.getChannelData(c);` +
		`for(var f=0,idx=c;f<frames;f++,idx+=channels){` +
		`var s=pcm[idx];` +
		`if(f<fadeFrames){s*=((f+1)/(fadeFrames+1));}` +
		`dst[f]=s;` +
		`if(c===0){levelAcc+=s*s;}` +
		`}` +
		`}` +
		`levelCount+=frames;` +
		`var src=ctx.createBufferSource();` +
		`src.buffer=ab;` +
		`src.connect(outNode);` +
		`activeSources.add(src);` +
		`scheduled++;` +
		`src.onended=function(){` +
		`if(activeSources.delete(src)){if(scheduled>0)scheduled--;}` +
		`try{src.disconnect();}catch(e){}` +
		`};` +
		`var dur=(typeof ab.duration==='number'&&ab.duration>0)?ab.duration:(frames/SAMPLE_RATE);` +
		`try{` +
		`src.start(nextTime);` +
		`nextTime+=dur;` +
		`}catch(e){` +
		`if(activeSources.delete(src)){if(scheduled>0)scheduled--;}` +
		`try{src.disconnect();}catch(e2){}` +
		`}` +
		`};` +
		`var receive=function(d){` +
		`if(!d||typeof d!=='object'||closed)return;` +
		`if(d.type==='pcmPort'&&d.port){` +
		`if(pcmPort&&pcmPort!==d.port){closePcmPort();}` +
		`pcmPort=d.port;` +
		`pcmPort.onmessage=function(m){if(m&&m.data)receive(m.data);};` +
		`try{if(typeof pcmPort.start==='function')pcmPort.start();}catch(e){}` +
		`return;` +
		`}` +
		`if(d.type==='getBufferSize'){` +
		`var nowT=(ctx&&typeof ctx.currentTime==='number')?ctx.currentTime:0;` +
		`var durMs=(!closed&&ctx&&ctx.state==='running'&&!agAudioMutedByShell&&nextTime>nowT)?Math.max(0,(nextTime-nowT)*1000):0;` +
		`var lv=levelCount>0?Math.sqrt(levelAcc/levelCount):0;` +
		`levelAcc=0;` +
		`levelCount=0;` +
		`try{ch.port2.postMessage({type:'audioBufferSize',size:scheduled,durationMs:durMs,underrunSamples:0,droppedOldest:droppedOldest,level:lv});}catch(e){}` +
		`return;` +
		`}` +
		`if(d.audioData){enqueue(d.audioData,!!d.quiet);return;}` +
		`if(d.quiet){return;}` +
		`};` +
		`ch.port2.onmessage=function(ev){if(ev&&ev.data)receive(ev.data);};` +
		`try{if(typeof ch.port2.start==='function')ch.port2.start();}catch(e){}` +
		`if(typeof ctx.addEventListener==='function'){` +
		`ctx.addEventListener('statechange',function(){` +
		`if(!ctx||ctx.state!=='running'){stopActiveSources();}` +
		`if(!ctx||ctx.state==='closed'){teardown();}` +
		`});` +
		`}` +
		`return outNode;` +
		`};` +
		`window.AudioWorkletNode=AudioWorkletNodePolyfill;` +
		`}` +
		`var onPassiveGesture=function(){if(!agAudioMutedByShell){resumeTrackedContexts();}};` +
		`['pointerdown','mousedown','touchstart','keydown','click'].forEach(function(ev){` +
		`window.addEventListener(ev,onPassiveGesture,{capture:true,passive:true});` +
		`});` +
		`var onForegroundTryResume=function(){` +
		`if(!agAudioMutedByShell&&(typeof document==='undefined'||document.visibilityState!=='hidden')){` +
		`resumeTrackedContexts();` +
		`}` +
		`};` +
		`window.addEventListener('focus',onForegroundTryResume,{passive:true});` +
		`window.addEventListener('pageshow',onForegroundTryResume,{passive:true});` +
		`if(typeof document!=='undefined'&&typeof document.addEventListener==='function'){` +
		`document.addEventListener('visibilitychange',function(){` +
		`if(!agAudioMutedByShell&&document.visibilityState==='visible'){resumeTrackedContexts();}` +
		`});` +
		`}` +
		`window.addEventListener('message',function(e){` +
		`if(!e||e.origin!==window.location.origin)return;` +
		`var msg=e.data;` +
		`if(!msg||typeof msg!=='object'||msg.type!=='ange-audio-control')return;` +
		`if(msg.action==='suspend'){` +
		`agAudioMutedByShell=true;` +
		`suspendTrackedContexts();` +
		`}else if(msg.action==='resume'||msg.action==='unlock'){` +
		`agAudioMutedByShell=false;` +
		`resumeTrackedContexts();` +
		`}` +
		`});` +
		`})();}catch(e){}`
}

// buildNativeCursorMapperJS intercepts Selkies PNG data-URI cursors via CSSStyleDeclaration.prototype.setProperty,
// hashes their pixel silhouette with 64-bit FNV-1a against /shell/api/cursor-map, and replaces the 33+ standard
// Linux Xcursor shapes with 0ms-cached host-native CSS cursors while letting custom website cursors pass through.
func buildNativeCursorMapperJS() string {
	return `try{(function(){` +
		`if(typeof CSSStyleDeclaration==='undefined'||!CSSStyleDeclaration.prototype||typeof CSSStyleDeclaration.prototype.setProperty!=='function')return;` +
		`var origSetProperty=CSSStyleDeclaration.prototype.setProperty;` +
		`if(origSetProperty.__angeCursorWrapped)return;` +
		`var hasBigInt=(typeof BigInt==='function');` +
		`var FNV_OFFSET=hasBigInt?BigInt('0xcbf29ce484222325'):null;` +
		`var FNV_PRIME=hasBigInt?BigInt('0x100000001b3'):null;` +
		`var MASK64=hasBigInt?BigInt('0xffffffffffffffff'):null;` +
		`var cursorMap=null;` +
		`var cursorCache=new Map();` +
		`var MAX_CACHE=512;` +
		`var inflight=new Set();` +
		`var lastTarget=null;` +
		`var sharedCanvas=null;` +
		`var sharedCtx=null;` +
		`var b64Re=/data:image\/png;base64,([A-Za-z0-9+/=]+)/;` +
		`var cachePut=function(k,v){` +
		`if(cursorCache.has(k)){cursorCache.delete(k);}` +
		`else if(cursorCache.size>=MAX_CACHE){` +
		`var firstKey=cursorCache.keys().next().value;` +
		`if(firstKey!==undefined)cursorCache.delete(firstKey);` +
		`}` +
		`cursorCache.set(k,v);` +
		`};` +
		`var computeCursorSigs=function(w,h,data){` +
		`if(!hasBigInt||w<=0||h<=0||!data)return null;` +
		`var hFull=FNV_OFFSET;` +
		`var codes=new Uint8Array(w*h);` +
		`var minX=w,minY=h,maxX=-1,maxY=-1;` +
		`var off=0;` +
		`for(var y=0;y<h;y++){` +
		`var rowBase=y*w;` +
		`for(var x=0;x<w;x++){` +
		`var a=data[off+3];` +
		`var c=0;` +
		`if(a>=128){` +
		`var r=data[off];` +
		`var g=data[off+1];` +
		`c=(r>g+30)?2:1;` +
		`if(x<minX)minX=x;` +
		`if(x>maxX)maxX=x;` +
		`if(y<minY)minY=y;` +
		`if(y>maxY)maxY=y;` +
		`}` +
		`codes[rowBase+x]=c;` +
		`hFull=((hFull^BigInt(c))*FNV_PRIME)&MASK64;` +
		`off+=4;` +
		`}` +
		`}` +
		`var fullHex=hFull.toString(16).padStart(16,'0');` +
		`var fullSig=w+'x'+h+':'+fullHex;` +
		`var trimSig='';` +
		`if(maxX>=minX&&maxY>=minY){` +
		`var tw=maxX-minX+1;` +
		`var th=maxY-minY+1;` +
		`var hTrim=FNV_OFFSET;` +
		`for(var ty=minY;ty<=maxY;ty++){` +
		`var rStart=ty*w+minX;` +
		`for(var tx=0;tx<tw;tx++){` +
		`hTrim=((hTrim^BigInt(codes[rStart+tx]))*FNV_PRIME)&MASK64;` +
		`}` +
		`}` +
		`trimSig='t:'+tw+'x'+th+':'+hTrim.toString(16).padStart(16,'0');` +
		`}` +
		`return{full:fullSig,trim:trimSig};` +
		`};` +
		`var resolveUncachedB64=function(b64,styleObj,priority){` +
		`if(!hasBigInt||!cursorMap||inflight.has(b64))return;` +
		`inflight.add(b64);` +
		`var img=new Image();` +
		`img.onload=function(){` +
		`inflight.delete(b64);` +
		`try{` +
		`var w=img.naturalWidth||img.width;` +
		`var h=img.naturalHeight||img.height;` +
		`if(!(w>0&&h>0&&w<=512&&h<=512)){cachePut(b64,false);return;}` +
		`if(!sharedCanvas){` +
		`sharedCanvas=document.createElement('canvas');` +
		`sharedCtx=sharedCanvas.getContext('2d',{willReadFrequently:true})||sharedCanvas.getContext('2d');` +
		`}` +
		`if(!sharedCtx)return;` +
		`if(sharedCanvas.width!==w)sharedCanvas.width=w;` +
		`if(sharedCanvas.height!==h)sharedCanvas.height=h;` +
		`sharedCtx.clearRect(0,0,w,h);` +
		`sharedCtx.drawImage(img,0,0);` +
		`var imgData=sharedCtx.getImageData(0,0,w,h);` +
		`var sigs=computeCursorSigs(w,h,imgData.data);` +
		`var nativeName=(sigs&&cursorMap)?(cursorMap[sigs.full]||(sigs.trim&&cursorMap[sigs.trim])||''):'';` +
		`if(nativeName){` +
		`cachePut(b64,nativeName);` +
		`if(styleObj){` +
		`var curVal='';` +
		`try{curVal=styleObj.getPropertyValue('cursor')||'';}catch(e){}` +
		`if((curVal&&curVal.indexOf(b64)!==-1)||(lastTarget&&lastTarget.style===styleObj&&lastTarget.b64===b64)){` +
		`origSetProperty.call(styleObj,'cursor',nativeName,priority||'important');` +
		`}` +
		`}` +
		`}else if(cursorMap!==null){` +
		`cachePut(b64,false);` +
		`}` +
		`}catch(e){}` +
		`};` +
		`img.onerror=function(){inflight.delete(b64);};` +
		`img.src='data:image/png;base64,'+b64;` +
		`};` +
		`var wrappedSetProperty=function(prop,val,priority){` +
		`if(prop&&String(prop).toLowerCase()==='cursor'&&typeof val==='string'&&val.indexOf('data:image/png;base64,')!==-1){` +
		`var m=b64Re.exec(val);` +
		`if(m&&m[1]){` +
		`var b64=m[1];` +
		`lastTarget={style:this,b64:b64,priority:priority||'important'};` +
		`if(cursorCache.has(b64)){` +
		`var hit=cursorCache.get(b64);` +
		`if(typeof hit==='string'&&hit){` +
		`return origSetProperty.call(this,prop,hit,priority);` +
		`}` +
		`if(hit===false){` +
		`return origSetProperty.call(this,prop,val,priority);` +
		`}` +
		`}` +
		`var res=origSetProperty.call(this,prop,val,priority);` +
		`if(cursorMap!==null){resolveUncachedB64(b64,this,priority);}` +
		`return res;` +
		`}` +
		`}` +
		`return origSetProperty.apply(this,arguments);` +
		`};` +
		`wrappedSetProperty.__angeCursorWrapped=true;` +
		`CSSStyleDeclaration.prototype.setProperty=wrappedSetProperty;` +
		`if(typeof window.fetch==='function'){` +
		`window.fetch('/shell/api/cursor-map',{credentials:'same-origin'})` +
		`.then(function(r){return(r&&r.ok)?r.json():null;})` +
		`.then(function(j){` +
		`cursorMap=(j&&j.map&&typeof j.map==='object')?j.map:{};` +
		`if(lastTarget&&lastTarget.b64&&!cursorCache.has(lastTarget.b64)){` +
		`resolveUncachedB64(lastTarget.b64,lastTarget.style,lastTarget.priority);` +
		`}` +
		`})` +
		`.catch(function(){cursorMap={};});` +
		`}` +
		`})();}catch(e){}`
}

// buildSelkiesFrameSyncJS provides lightweight same-origin video frame synchronization and
// Selkies primary-client KILL disconnect detection between Selkies (/_s/) and outer shell.html.
func buildSelkiesFrameSyncJS() string {
	return `try{(function(){` +
		`if(typeof window==='undefined'||!window.parent||window.parent===window)return;` +
		`var streamKilled=false;` +
		`var postReady=function(seq){` +
		`try{window.parent.postMessage({type:'ange-frame-ready',seq:seq},window.location.origin);}catch(e){}` +
		`};` +
		`var postKilled=function(seq){` +
		`var payload={type:'ange-stream-killed'};` +
		`if(typeof seq==='number')payload.seq=seq;` +
		`try{window.parent.postMessage(payload,window.location.origin);}catch(e){}` +
		`};` +
		`var isKillString=function(raw){` +
		`if(typeof raw!=='string'||!raw)return false;` +
		`var t=raw.trim();` +
		`if(!t)return false;` +
		`return t==='KILL'||/^KILL(?:[\s,:]|$)/i.test(t)||/connection\s+killed/i.test(t)||/connection\s+terminated/i.test(t)||/new\s+primary\s+client\s+connected/i.test(t);` +
		`};` +
		`var extractKillFromData=function(data){` +
		`if(!data)return false;` +
		`if(typeof data==='string')return isKillString(data);` +
		`try{` +
		`if(typeof TextDecoder==='function'){` +
		`if(data instanceof ArrayBuffer&&data.byteLength>0&&data.byteLength<=256){` +
		`return isKillString(new TextDecoder().decode(new Uint8Array(data)));` +
		`}` +
		`if(ArrayBuffer.isView&&ArrayBuffer.isView(data)&&data.byteLength>0&&data.byteLength<=256){` +
		`return isKillString(new TextDecoder().decode(data));` +
		`}` +
		`}` +
		`}catch(e){}` +
		`return false;` +
		`};` +
		`var hasDomKillBanner=function(){` +
		`if(typeof document==='undefined')return false;` +
		`var root=document.body||document.documentElement;` +
		`if(!root)return false;` +
		`var txt='';` +
		`try{txt=String(root.textContent||root.innerText||'');}catch(e){}` +
		`if(!txt)return false;` +
		`return /connection\s+terminated/i.test(txt)||/connection\s+killed/i.test(txt)||/new\s+primary\s+client\s+connected/i.test(txt);` +
		`};` +
		`var markStreamKilled=function(seq){` +
		`var first=!streamKilled;` +
		`streamKilled=true;` +
		`if(typeof seq==='number'){postKilled(seq);return;}` +
		`if(first){postKilled();}` +
		`};` +
		`if(typeof window.WebSocket==='function'){` +
		`var OrigWS=window.WebSocket;` +
		`if(!OrigWS.__angeKillWrapped){` +
		`var attachWSProbe=function(ws){` +
		`if(!ws||ws.__angeKillProbed)return ws;` +
		`try{ws.__angeKillProbed=true;}catch(e){}` +
		`if(typeof ws.addEventListener==='function'){` +
		`try{ws.addEventListener('message',function(ev){if(ev&&extractKillFromData(ev.data)){markStreamKilled();}});}catch(e){}` +
		`}` +
		`return ws;` +
		`};` +
		`if(OrigWS.prototype&&typeof OrigWS.prototype.addEventListener==='function'&&!OrigWS.prototype.addEventListener.__angeKillWrapped){` +
		`var origAddEL=OrigWS.prototype.addEventListener;` +
		`var wrappedAddEL=function(type,listener,options){` +
		`attachWSProbe(this);` +
		`return origAddEL.apply(this,arguments);` +
		`};` +
		`wrappedAddEL.__angeKillWrapped=true;` +
		`try{OrigWS.prototype.addEventListener=wrappedAddEL;}catch(e){}` +
		`}` +
		`var WrappedWS=function(url,protocols){` +
		`var ws=(arguments.length>1&&protocols!==undefined)?new OrigWS(url,protocols):new OrigWS(url);` +
		`return attachWSProbe(ws);` +
		`};` +
		`WrappedWS.__angeKillWrapped=true;` +
		`WrappedWS.prototype=OrigWS.prototype;` +
		`try{Object.setPrototypeOf(WrappedWS,OrigWS);}catch(e){}` +
		`var wsConsts=['CONNECTING','OPEN','CLOSING','CLOSED'];` +
		`for(var wi=0;wi<wsConsts.length;wi++){` +
		`var k=wsConsts[wi];` +
		`if(k in OrigWS){try{WrappedWS[k]=OrigWS[k];}catch(e){}}` +
		`}` +
		`try{window.WebSocket=WrappedWS;}catch(e){}` +
		`}` +
		`}` +
		`var unrefTimer=function(t){` +
		`if(t&&typeof t.unref==='function'){try{t.unref();}catch(e){}}` +
		`return t;` +
		`};` +
		`var isElementVisible=function(el){` +
		`if(!el||el.isConnected===false)return false;` +
		`if(typeof window.getComputedStyle==='function'){` +
		`try{` +
		`var cs=window.getComputedStyle(el);` +
		`if(cs&&(cs.display==='none'||cs.visibility==='hidden'||cs.opacity==='0'))return false;` +
		`}catch(e){}` +
		`}else if(el.style&&(el.style.display==='none'||el.style.visibility==='hidden'||el.style.opacity==='0')){` +
		`return false;` +
		`}` +
		`if(typeof el.getBoundingClientRect==='function'){` +
		`try{` +
		`var r=el.getBoundingClientRect();` +
		`if(!r||!(r.width>0&&r.height>0))return false;` +
		`}catch(e){}` +
		`}` +
		`return true;` +
		`};` +
		`var isVideoFrameReady=function(v){` +
		`if(!v||!isElementVisible(v))return false;` +
		`if(!(v.readyState>=2)||v.paused)return false;` +
		`if(typeof v.videoWidth==='number'||typeof v.videoHeight==='number'){` +
		`return v.videoWidth>0&&v.videoHeight>0;` +
		`}` +
		`return true;` +
		`};` +
		`var findActiveVideo=function(){` +
		`if(typeof document==='undefined'||typeof document.querySelectorAll!=='function')return null;` +
		`var vids=document.querySelectorAll('video');` +
		`if(!vids||!vids.length)return null;` +
		`var secondary=null;` +
		`for(var i=0;i<vids.length;i++){` +
		`var v=vids[i];` +
		`if(!isVideoFrameReady(v))continue;` +
		`if(v.id==='videoStream')return v;` +
		`if(!secondary)secondary=v;` +
		`}` +
		`return secondary;` +
		`};` +
		`var findVisibleCanvas=function(){` +
		`if(typeof document==='undefined'||typeof document.querySelectorAll!=='function')return null;` +
		`var list=document.querySelectorAll('canvas');` +
		`if(!list||!list.length)return null;` +
		`var secondary=null;` +
		`for(var i=0;i<list.length;i++){` +
		`var c=list[i];` +
		`if(!c||!isElementVisible(c)||!(c.width>0&&c.height>0))continue;` +
		`if(c.id==='videoCanvas')return c;` +
		`if(!secondary)secondary=c;` +
		`}` +
		`return secondary;` +
		`};` +
		`var probeCanvas=null,probeCtx=null;` +
		`var canvasHasNonEmptyPixels=function(c){` +
		`if(!c||!(c.width>0&&c.height>0))return false;` +
		`try{` +
		`if(!probeCanvas&&typeof document!=='undefined'&&typeof document.createElement==='function'){` +
		`probeCanvas=document.createElement('canvas');` +
		`if(probeCanvas){` +
		`probeCanvas.width=8;` +
		`probeCanvas.height=8;` +
		`if(typeof probeCanvas.getContext==='function'){` +
		`probeCtx=probeCanvas.getContext('2d',{willReadFrequently:true})||probeCanvas.getContext('2d');` +
		`}` +
		`}` +
		`}` +
		`if(!probeCtx||typeof probeCtx.drawImage!=='function'||typeof probeCtx.getImageData!=='function')return false;` +
		`probeCtx.clearRect(0,0,8,8);` +
		`probeCtx.drawImage(c,0,0,8,8);` +
		`var img=probeCtx.getImageData(0,0,8,8);` +
		`var d=img&&img.data;` +
		`if(!d||d.length<4)return false;` +
		`for(var i=0;i<d.length;i+=4){` +
		`if(d[i+3]>0&&(d[i]>2||d[i+1]>2||d[i+2]>2))return true;` +
		`}` +
		`}catch(e){}` +
		`return false;` +
		`};` +
		`var runSingleRAF=function(cb){` +
		`var raf=(typeof window.requestAnimationFrame==='function')?window.requestAnimationFrame:function(fn){return unrefTimer(setTimeout(fn,16));};` +
		`raf(cb);` +
		`};` +
		`var runDoubleRAF=function(cb){` +
		`var raf=(typeof window.requestAnimationFrame==='function')?window.requestAnimationFrame:function(fn){return unrefTimer(setTimeout(fn,16));};` +
		`raf(function(){raf(cb);});` +
		`};` +
		`var waitFreshFrames=function(seq){` +
		`if(streamKilled||hasDomKillBanner()){markStreamKilled(seq);return;}` +
		`var done=false,guardTimer=null,pollTimer=null;` +
		`var finish=function(){` +
		`if(done)return;` +
		`done=true;` +
		`if(guardTimer!==null){clearTimeout(guardTimer);guardTimer=null;}` +
		`if(pollTimer!==null){clearInterval(pollTimer);pollTimer=null;}` +
		`if(streamKilled||hasDomKillBanner()){markStreamKilled(seq);return;}` +
		`postReady(seq);` +
		`};` +
		`var tryArmFreshSource=function(){` +
		`if(done)return true;` +
		`var v=findActiveVideo();` +
		`if(v){` +
		`if(pollTimer!==null){clearInterval(pollTimer);pollTimer=null;}` +
		`if(typeof v.requestVideoFrameCallback==='function'){` +
		`if(guardTimer!==null)clearTimeout(guardTimer);` +
		`guardTimer=unrefTimer(setTimeout(finish,180));` +
		`try{` +
		`v.requestVideoFrameCallback(function(){` +
		`if(done)return;` +
		`try{v.requestVideoFrameCallback(finish);}catch(e2){finish();}` +
		`});` +
		`return true;` +
		`}catch(e){}` +
		`}` +
		`runDoubleRAF(finish);` +
		`return true;` +
		`}` +
		`var c=findVisibleCanvas();` +
		`if(c&&canvasHasNonEmptyPixels(c)){` +
		`if(pollTimer!==null){clearInterval(pollTimer);pollTimer=null;}` +
		`if(guardTimer!==null)clearTimeout(guardTimer);` +
		`guardTimer=unrefTimer(setTimeout(finish,180));` +
		`runDoubleRAF(finish);` +
		`return true;` +
		`}` +
		`return false;` +
		`};` +
		`if(tryArmFreshSource())return;` +
		`guardTimer=unrefTimer(setTimeout(finish,450));` +
		`pollTimer=unrefTimer(setInterval(tryArmFreshSource,35));` +
		`};` +
		`window.addEventListener('message',function(e){` +
		`if(!e||e.origin!==window.location.origin)return;` +
		`var msg=e.data;` +
		`if(!msg||typeof msg!=='object'||msg.type!=='ange-frame-sync')return;` +
		`var seq=(typeof msg.seq==='number')?msg.seq:0;` +
		`if(streamKilled||hasDomKillBanner()){markStreamKilled(seq);return;}` +
		`waitFreshFrames(seq);` +
		`});` +
		`if(typeof window.addEventListener==='function'){` +
		`window.addEventListener('pointerdown',function(){` +
		`if(streamKilled||hasDomKillBanner()){` +
		`streamKilled=true;` +
		`try{window.parent.postMessage({type:'ange-stream-focus-killed'},window.location.origin);}catch(e){}` +
		`}` +
		`},{capture:true,passive:true});` +
		`}` +
		`var bootNotified=false,bootArmed=false,bootGuard=null,bootPollTimer=null,bootMo=null;` +
		`var stopBootWatchers=function(){` +
		`if(bootPollTimer!==null){clearInterval(bootPollTimer);bootPollTimer=null;}` +
		`if(bootMo!==null){try{bootMo.disconnect();}catch(e){}bootMo=null;}` +
		`};` +
		`var notifyBootReady=function(){` +
		`if(bootNotified)return;` +
		`bootNotified=true;` +
		`stopBootWatchers();` +
		`if(bootGuard!==null){clearTimeout(bootGuard);bootGuard=null;}` +
		`if(streamKilled||hasDomKillBanner()){markStreamKilled();return;}` +
		`postReady(0);` +
		`};` +
		`var probeBootOnce=function(){` +
		`if(bootNotified||bootArmed){stopBootWatchers();return;}` +
		`if(streamKilled||hasDomKillBanner()){stopBootWatchers();markStreamKilled();return;}` +
		`var v=findActiveVideo();` +
		`if(v){` +
		`bootArmed=true;` +
		`stopBootWatchers();` +
		`if(typeof v.requestVideoFrameCallback==='function'){` +
		`var g=unrefTimer(setTimeout(notifyBootReady,180));` +
		`try{v.requestVideoFrameCallback(function(){clearTimeout(g);notifyBootReady();});return;}catch(e){clearTimeout(g);}` +
		`}` +
		`runDoubleRAF(notifyBootReady);` +
		`return;` +
		`}` +
		`if(typeof document!=='undefined'&&typeof document.querySelectorAll==='function'){` +
		`var allVids=document.querySelectorAll('video');` +
		`for(var vi=0;allVids&&vi<allVids.length;vi++){` +
		`var candV=allVids[vi];` +
		`if(candV&&!candV.__angeBootHooked&&typeof candV.addEventListener==='function'){` +
		`try{candV.__angeBootHooked=true;}catch(e){}` +
		`candV.addEventListener('loadeddata',probeBootOnce);` +
		`candV.addEventListener('playing',probeBootOnce);` +
		`candV.addEventListener('resize',probeBootOnce);` +
		`}` +
		`}` +
		`}` +
		`var c=findVisibleCanvas();` +
		`if(c&&canvasHasNonEmptyPixels(c)){` +
		`bootArmed=true;` +
		`stopBootWatchers();` +
		`runSingleRAF(notifyBootReady);` +
		`}` +
		`};` +
		`bootGuard=unrefTimer(setTimeout(notifyBootReady,1800));` +
		`var armDomKillObserver=function(){` +
		`if(hasDomKillBanner()){markStreamKilled();}` +
		`if(typeof MutationObserver==='function'&&typeof document!=='undefined'&&document.documentElement){` +
		`var killMo=new MutationObserver(function(){` +
		`if(!streamKilled&&hasDomKillBanner()){markStreamKilled();}` +
		`});` +
		`try{killMo.observe(document.documentElement,{childList:true,subtree:true,characterData:true});}catch(e){}` +
		`}` +
		`};` +
		`var initBootProbe=function(){` +
		`armDomKillObserver();` +
		`probeBootOnce();` +
		`if(bootNotified||bootArmed)return;` +
		`bootPollTimer=unrefTimer(setInterval(probeBootOnce,40));` +
		`if(typeof MutationObserver==='function'&&typeof document!=='undefined'&&document.documentElement){` +
		`bootMo=new MutationObserver(probeBootOnce);` +
		`try{bootMo.observe(document.documentElement,{childList:true,subtree:true,attributes:true,attributeFilter:['style','class','hidden']});}catch(e){}` +
		`}` +
		`};` +
		`if(typeof document!=='undefined'&&document.readyState==='loading'&&typeof document.addEventListener==='function'){` +
		`document.addEventListener('DOMContentLoaded',initBootProbe,{once:true});` +
		`}else{` +
		`initBootProbe();` +
		`}` +
		`})();}catch(e){}`
}
