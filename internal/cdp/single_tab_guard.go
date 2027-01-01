package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// SingleTabNavigateBindingName is the fallback CDP Runtime.addBinding function invoked by
	// SingleTabInterceptScript when a cross-origin sandboxed frame cannot set window.top.location directly.
	SingleTabNavigateBindingName = "__angeSingleTabNavigate"

	defaultSingleTabObservationWindow = 180 * time.Millisecond
	defaultSingleTabDisarmTimeout     = 1500 * time.Millisecond
)

// SingleTabGuardController is an optional capability on Inspector / TabController implementations
// enforcing strict single-tab mode (Scheme A) across both page-level DOM/JS hooks and Browser-level CDP target guards.
type SingleTabGuardController interface {
	EnableSingleTabGuard(ctx context.Context, preferredPrimaryTabID string) error
	DisableSingleTabGuard()
	IsSingleTabGuardActive() bool
	SetSingleTabPrimaryTarget(tabID string)
	SingleTabPrimaryTarget() string
	BeginManagedSingleTabTransition(ttl time.Duration) (end func())
	AllowTemporarySingleTabTarget(targetID string, ttl time.Duration)
}

// IsExtensionAutoOnboardingURL reports whether raw is a known browser extension post-install / welcome / thank-you page.
func IsExtensionAutoOnboardingURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	var onboardingTokens = [...]string{
		"post-install",
		"postinstall",
		"thankyou",
		"thank-you",
		"welcome",
		"onboarding",
	}
	if strings.EqualFold(u.Scheme, "chrome-extension") {
		if !isValidChromeExtensionID(strings.ToLower(u.Host)) {
			return false
		}
		lp := strings.ToLower(u.Path)
		for _, tok := range onboardingTokens {
			if strings.Contains(lp, tok) {
				return true
			}
		}
		return false
	}
	if strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http") {
		host := strings.ToLower(u.Hostname())
		if host == "adguard.com" || strings.HasSuffix(host, ".adguard.com") {
			lp := strings.ToLower(u.Path)
			for _, tok := range onboardingTokens {
				if strings.Contains(lp, "/"+tok) {
					return true
				}
			}
		}
	}
	return false
}

// SingleTabInterceptScript returns the self-contained page script injected via Page.addScriptToEvaluateOnNewDocument
// and Runtime.evaluate when strict Single-Tab Mode (Scheme A) is enabled.
func SingleTabInterceptScript() string {
	return `(function() {
  try {
    window.__angeSingleTabDisabled = false;
    if (window.__angeSingleTabInstalled) return;
    window.__angeSingleTabInstalled = true;

    function getBaseTarget() {
      try {
        if (typeof document !== 'undefined' && document && typeof document.querySelector === 'function') {
          var baseEl = document.querySelector('base[target]');
          if (baseEl && typeof baseEl.getAttribute === 'function') {
            return (baseEl.getAttribute('target') || '').trim();
          }
        }
      } catch (_e) {}
      return '';
    }

    function hasNamedInPageFrame(frameName) {
      if (!frameName) return false;
      try {
        if (typeof document !== 'undefined' && document && typeof document.querySelectorAll === 'function') {
          var frames = document.querySelectorAll('iframe[name], frame[name]');
          for (var i = 0; i < frames.length; i++) {
            var f = frames[i];
            if (f && typeof f.getAttribute === 'function' && f.getAttribute('name') === frameName) {
              return true;
            }
          }
        }
      } catch (_e) {}
      return false;
    }

    function isInPageFrameOrSelfTarget(rawTarget) {
      var t = (rawTarget === undefined || rawTarget === null) ? '' : String(rawTarget).trim();
      if (!t) return true;
      var lt = t.toLowerCase();
      if (lt === '_self' || lt === '_parent' || lt === '_top') return true;
      if (lt === '_blank') return false;
      return hasNamedInPageFrame(t);
    }

    function isInPageFrameOrSelfLinkTarget(el) {
      var raw = (el && typeof el.getAttribute === 'function' ? el.getAttribute('target') : '') || '';
      var eff = raw.trim() || getBaseTarget();
      return isInPageFrameOrSelfTarget(eff);
    }

    function resolveSingleTabUrl(rawHref) {
      if (rawHref === undefined || rawHref === null) {
        return { kind: 'blank', url: '' };
      }
      var trimmed = String(rawHref).trim();
      if (!trimmed || trimmed.toLowerCase() === 'about:blank') {
        return { kind: 'blank', url: '' };
      }
      var compact = trimmed.replace(/[\u0000-\u0020]+/g, '').toLowerCase();
      if (compact.indexOf('javascript:') === 0) {
        return { kind: 'ignore', url: '' };
      }
      try {
        var base = (typeof document !== 'undefined' && document && document.baseURI)
          ? document.baseURI
          : (window.location ? window.location.href : '');
        var u = base ? new URL(trimmed, base) : new URL(trimmed);
        var p = (u.protocol || '').toLowerCase();
        if (p === 'about:' && u.href.toLowerCase() === 'about:blank') {
          return { kind: 'blank', url: '' };
        }
        if (p === 'javascript:' || p === 'mailto:' || p === 'tel:' || p === 'sms:' || p === 'data:' || p === 'blob:') {
          return { kind: 'ignore', url: '' };
        }
        if (p === 'http:' || p === 'https:' || p === 'chrome:' || p === 'chrome-extension:' || p === 'file:') {
          return { kind: 'nav', url: u.href };
        }
        return { kind: 'ignore', url: '' };
      } catch (_e) {
        return { kind: 'ignore', url: '' };
      }
    }

    function navigateCurrentTab(resolvedUrl, useReplace) {
      if (window.__angeSingleTabDisabled || !resolvedUrl) return false;
      try {
        var topWin = (window.top && window.top.location) ? window.top : window;
        if (useReplace && typeof topWin.location.replace === 'function') {
          topWin.location.replace(resolvedUrl);
          return true;
        }
        if (typeof topWin.location.assign === 'function') {
          topWin.location.assign(resolvedUrl);
          return true;
        }
        topWin.location.href = resolvedUrl;
        return true;
      } catch (_topErr) {}

      var fn = window.__angeSingleTabNavigate;
      if (typeof fn === 'function') {
        try {
          fn(JSON.stringify({ url: resolvedUrl, replace: Boolean(useReplace) }));
          return true;
        } catch (_bErr) {}
      }
      try {
        if (useReplace && window.location && typeof window.location.replace === 'function') {
          window.location.replace(resolvedUrl);
          return true;
        }
        if (window.location && typeof window.location.assign === 'function') {
          window.location.assign(resolvedUrl);
          return true;
        }
      } catch (_locErr) {}
      return false;
    }

    function findHyperlink(e) {
      var path = (e && typeof e.composedPath === 'function') ? e.composedPath() : null;
      if (path && path.length) {
        for (var i = 0; i < path.length; i++) {
          var node = path[i];
          if (!node || typeof node.tagName !== 'string') continue;
          var tag = node.tagName.toUpperCase();
          if ((tag === 'A' || tag === 'AREA') && typeof node.hasAttribute === 'function' && node.hasAttribute('href')) {
            return node;
          }
        }
        return null;
      }
      var cur = e ? e.target : null;
      while (cur && cur !== document && cur !== window) {
        if (typeof cur.tagName === 'string') {
          var t = cur.tagName.toUpperCase();
          if ((t === 'A' || t === 'AREA') && typeof cur.hasAttribute === 'function' && cur.hasAttribute('href')) {
            return cur;
          }
        }
        cur = cur.parentNode || cur.host || null;
      }
      return null;
    }

    function findInEventPath(e, matchFn) {
      var path = (e && typeof e.composedPath === 'function') ? e.composedPath() : null;
      if (path && path.length) {
        for (var i = 0; i < path.length; i++) {
          if (path[i] && matchFn(path[i])) return path[i];
        }
        return null;
      }
      var cur = e ? e.target : null;
      while (cur && cur !== document && cur !== window) {
        if (matchFn(cur)) return cur;
        cur = cur.parentNode || cur.host || null;
      }
      return null;
    }

    function isSubmitterElement(node) {
      if (!node || typeof node.tagName !== 'string') return false;
      var tag = node.tagName.toUpperCase();
      if (tag === 'BUTTON') {
        var bt = ((typeof node.getAttribute === 'function' ? node.getAttribute('type') : node.type) || 'submit').toLowerCase();
        return bt !== 'button' && bt !== 'reset';
      }
      if (tag === 'INPUT') {
        var it = ((typeof node.getAttribute === 'function' ? node.getAttribute('type') : node.type) || '').toLowerCase();
        return it === 'submit' || it === 'image';
      }
      return false;
    }

    function rewriteFormTargetToSelf(form, submitter) {
      if (window.__angeSingleTabDisabled) return;
      if (submitter && typeof submitter.getAttribute === 'function' && typeof submitter.setAttribute === 'function') {
        var ft = (submitter.getAttribute('formtarget') || '').trim();
        if (ft && !isInPageFrameOrSelfTarget(ft)) {
          submitter.setAttribute('formtarget', '_self');
          try { submitter.formTarget = '_self'; } catch (_e) {}
        }
      }
      if (form && typeof form.getAttribute === 'function' && typeof form.setAttribute === 'function') {
        var rawTarget = (form.getAttribute('target') || '').trim();
        var effTarget = rawTarget || getBaseTarget();
        if (effTarget && !isInPageFrameOrSelfTarget(effTarget)) {
          form.setAttribute('target', '_self');
          try { form.target = '_self'; } catch (_e) {}
        }
      }
    }

    var lastSubmitter = null;
    window.addEventListener('click', function(e) {
      if (window.__angeSingleTabDisabled) return;
      var btn = findInEventPath(e, isSubmitterElement);
      if (btn) {
        lastSubmitter = btn;
        var form = btn.form || findInEventPath(e, function(n) {
          return n && typeof n.tagName === 'string' && n.tagName.toUpperCase() === 'FORM';
        });
        rewriteFormTargetToSelf(form, btn);
      }
    }, true);

    window.addEventListener('submit', function(e) {
      if (window.__angeSingleTabDisabled) return;
      var form = findInEventPath(e, function(n) {
        return n && typeof n.tagName === 'string' && n.tagName.toUpperCase() === 'FORM';
      });
      var sub = (e && e.submitter) ? e.submitter : lastSubmitter;
      lastSubmitter = null;
      rewriteFormTargetToSelf(form, sub);
    }, true);

    if (typeof HTMLFormElement !== 'undefined' && HTMLFormElement && HTMLFormElement.prototype) {
      var origSubmit = HTMLFormElement.prototype.submit;
      if (typeof origSubmit === 'function') {
        HTMLFormElement.prototype.submit = function() {
          rewriteFormTargetToSelf(this, null);
          return origSubmit.apply(this, arguments);
        };
      }
      var origRequestSubmit = HTMLFormElement.prototype.requestSubmit;
      if (typeof origRequestSubmit === 'function') {
        HTMLFormElement.prototype.requestSubmit = function(submitter) {
          rewriteFormTargetToSelf(this, submitter || null);
          return origRequestSubmit.apply(this, arguments);
        };
      }
    }

    window.addEventListener('click', function(e) {
      if (window.__angeSingleTabDisabled) return;
      if (!e || e.defaultPrevented || e.button !== 0 || e.altKey) return;
      var el = findHyperlink(e);
      if (!el) return;
      if (typeof el.hasAttribute === 'function' && el.hasAttribute('download')) return;
      var r = resolveSingleTabUrl(el.getAttribute('href'));
      if (r.kind !== 'nav') return;
      var modNewTab = Boolean(e.ctrlKey || e.metaKey || e.shiftKey);
      var extTarget = !isInPageFrameOrSelfLinkTarget(el);
      if (!modNewTab && !extTarget) return;
      if (navigateCurrentTab(r.url, false)) {
        e.preventDefault();
      }
    }, false);

    window.addEventListener('auxclick', function(e) {
      if (window.__angeSingleTabDisabled) return;
      if (!e || e.defaultPrevented || e.button !== 1 || e.altKey) return;
      var el = findHyperlink(e);
      if (!el) return;
      if (typeof el.hasAttribute === 'function' && el.hasAttribute('download')) return;
      var r = resolveSingleTabUrl(el.getAttribute('href'));
      if (r.kind !== 'nav') return;
      if (navigateCurrentTab(r.url, false)) {
        e.preventDefault();
      }
    }, false);

    function makeSingleTabWindowProxy(initialHref) {
      var currentHref = initialHref || 'about:blank';
      var isClosed = false;

      function applyProxyUrl(nextVal, useReplace) {
        if (window.__angeSingleTabDisabled) return;
        var r = resolveSingleTabUrl(nextVal === undefined || nextVal === null ? '' : String(nextVal));
        if (r.kind === 'nav') {
          currentHref = r.url;
          navigateCurrentTab(r.url, Boolean(useReplace));
        }
      }

      var locProxy = {
        assign: function(u) { applyProxyUrl(u, false); },
        replace: function(u) { applyProxyUrl(u, true); },
        reload: function() {},
        toString: function() { return currentHref; }
      };
      Object.defineProperty(locProxy, 'href', {
        configurable: true,
        enumerable: true,
        get: function() { return currentHref; },
        set: function(v) { applyProxyUrl(v, false); }
      });

      var docStub = {
        title: '',
        body: {},
        location: locProxy,
        open: function() { return docStub; },
        write: function() {},
        writeln: function() {},
        close: function() {}
      };

      var proxyWin = {
        opener: window,
        document: docStub,
        focus: function() {},
        blur: function() {},
        close: function() { isClosed = true; },
        postMessage: function() {},
        addEventListener: function() {},
        removeEventListener: function() {}
      };
      Object.defineProperty(proxyWin, 'closed', {
        configurable: true,
        enumerable: true,
        get: function() { return isClosed; }
      });
      Object.defineProperty(proxyWin, 'location', {
        configurable: true,
        enumerable: true,
        get: function() { return locProxy; },
        set: function(v) { applyProxyUrl(v, false); }
      });
      return proxyWin;
    }

    var origOpen = window.open;
    if (typeof origOpen === 'function') {
      var wrappedOpen = function(url, target, features) {
        if (window.__angeSingleTabDisabled) {
          return origOpen.apply(this, arguments);
        }
        var effTarget = (target === undefined || target === null || String(target).trim() === '')
          ? '_blank'
          : String(target).trim();
        if (isInPageFrameOrSelfTarget(effTarget)) {
          var lt = effTarget.toLowerCase();
          if (lt !== '_self' && lt !== '_parent' && lt !== '_top') {
            return origOpen.apply(this, arguments);
          }
          var rSelf = resolveSingleTabUrl(url);
          if (rSelf.kind === 'nav') {
            navigateCurrentTab(rSelf.url, false);
            return makeSingleTabWindowProxy(rSelf.url);
          }
          return makeSingleTabWindowProxy('about:blank');
        }

        var r = resolveSingleTabUrl(url);
        if (r.kind === 'nav') {
          navigateCurrentTab(r.url, false);
          return makeSingleTabWindowProxy(r.url);
        }
        return makeSingleTabWindowProxy('about:blank');
      };
      try {
        window.open = wrappedOpen;
      } catch (_e) {}
    }
  } catch (_err) {}
})();`
}

func isIgnoredInternalSingleTabURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	if u == "" {
		return false
	}
	if strings.HasPrefix(u, "devtools:") ||
		strings.HasPrefix(u, "chrome-untrusted:") ||
		strings.HasPrefix(u, "chrome-error:") ||
		strings.HasPrefix(u, "chrome://tab-search") ||
		strings.HasPrefix(u, "chrome://omnibox") {
		return true
	}
	return IsAppLauncherBlankURL(raw)
}

func isBlankOrNewTabSingleTabURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	switch u {
	case "", "about:blank", "chrome://newtab", "chrome://newtab/",
		"chrome://new-tab-page", "chrome://new-tab-page/",
		"chrome://new-tab-page-third-party", "chrome://new-tab-page-third-party/",
		"chrome://welcome", "chrome://welcome/":
		return true
	default:
		return false
	}
}

func isTransferableSingleTabURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || isBlankOrNewTabSingleTabURL(trimmed) || isIgnoredInternalSingleTabURL(trimmed) || IsExtensionAutoOnboardingURL(trimmed) {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "javascript:") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "chrome", "chrome-extension", "file":
		return true
	default:
		return false
	}
}

type singleTabPageSession struct {
	sessionID string
	targetID  string
	armed     bool
	scriptID  string
}

type singleTabObservedTarget struct {
	targetID         string
	url              string
	browserContextID string
	closing          bool
	obsTimer         *time.Timer
}

type singleTabTargetInfo struct {
	TargetID         string `json:"targetId"`
	Type             string `json:"type"`
	Title            string `json:"title"`
	URL              string `json:"url"`
	BrowserContextID string `json:"browserContextId"`
}

type singleTabConn struct {
	guard *SingleTabGuard
	ws    *wsConn

	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[int]chan emulRPCResp
	closedErr error

	events *emulEventQueue

	armMu      sync.Mutex
	sessionsMu sync.Mutex
	bySession  map[string]*singleTabPageSession
	byTarget   map[string]string

	done      chan struct{}
	closeOnce sync.Once
}

func newSingleTabConn(guard *SingleTabGuard, ws *wsConn) *singleTabConn {
	sc := &singleTabConn{
		guard:     guard,
		ws:        ws,
		pending:   make(map[int]chan emulRPCResp),
		events:    newEmulEventQueue(),
		bySession: make(map[string]*singleTabPageSession),
		byTarget:  make(map[string]string),
		done:      make(chan struct{}),
	}
	go sc.readLoop()
	go sc.eventLoop()
	return sc
}

func (sc *singleTabConn) isClosed() bool {
	select {
	case <-sc.done:
		return true
	default:
		return false
	}
}

func (sc *singleTabConn) closeWithError(cause error, notifyLost bool) {
	sc.closeOnce.Do(func() {
		if cause == nil {
			cause = errors.New("cdp single tab guard connection closed")
		}
		sc.events.close()
		_ = sc.ws.writeFrame(0x8, nil)
		_ = sc.ws.Close()

		sc.pendingMu.Lock()
		sc.closedErr = cause
		for id, ch := range sc.pending {
			ch <- emulRPCResp{err: cause}
			delete(sc.pending, id)
		}
		sc.pendingMu.Unlock()

		close(sc.done)
		if notifyLost && sc.guard != nil {
			sc.guard.onConnUnexpectedClose(sc)
		}
	})
}

func (sc *singleTabConn) readLoop() {
	for {
		msg, err := sc.ws.readTextMessage()
		if err != nil {
			sc.closeWithError(err, true)
			return
		}
		var env rpcEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID == 0 && env.Method != "" {
			sc.events.push(emulEvent{
				sessionID: env.SessionID,
				method:    env.Method,
				params:    env.Params,
			})
			continue
		}
		if env.ID != 0 {
			var resp emulRPCResp
			if env.Error != nil {
				resp.err = fmt.Errorf("cdp %d: %s", env.Error.Code, env.Error.Message)
			} else {
				resp.result = env.Result
			}
			sc.pendingMu.Lock()
			ch, ok := sc.pending[env.ID]
			if ok {
				delete(sc.pending, env.ID)
			}
			sc.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
	}
}

func (sc *singleTabConn) callRPC(ctx context.Context, sessionID, method string, params any, resultDst any) error {
	id := int(sc.nextID.Add(1))
	ch := make(chan emulRPCResp, 1)

	sc.pendingMu.Lock()
	if sc.closedErr != nil {
		err := sc.closedErr
		sc.pendingMu.Unlock()
		return err
	}
	sc.pending[id] = ch
	sc.pendingMu.Unlock()

	raw, err := json.Marshal(rpcRequest{
		ID:        id,
		Method:    method,
		Params:    params,
		SessionID: sessionID,
	})
	if err != nil {
		sc.pendingMu.Lock()
		delete(sc.pending, id)
		sc.pendingMu.Unlock()
		return err
	}

	if err := sc.ws.writeFrameContext(ctx, 0x1, raw); err != nil {
		sc.pendingMu.Lock()
		delete(sc.pending, id)
		sc.pendingMu.Unlock()
		if ctx.Err() == nil {
			sc.closeWithError(err, true)
		}
		return err
	}

	select {
	case resp := <-ch:
		if resp.err != nil {
			return fmt.Errorf("cdp %s error: %w", method, resp.err)
		}
		if resultDst != nil && len(resp.result) > 0 {
			if err := json.Unmarshal(resp.result, resultDst); err != nil {
				return fmt.Errorf("cdp %s decode: %w", method, err)
			}
		}
		return nil
	case <-sc.done:
		return errors.New("cdp single tab guard connection closed during rpc")
	case <-ctx.Done():
		sc.pendingMu.Lock()
		delete(sc.pending, id)
		sc.pendingMu.Unlock()
		return ctx.Err()
	}
}

func (sc *singleTabConn) registerPageSession(sessionID, targetID string) *singleTabPageSession {
	sc.sessionsMu.Lock()
	defer sc.sessionsMu.Unlock()
	if existing, ok := sc.bySession[sessionID]; ok {
		if targetID != "" && existing.targetID == "" {
			existing.targetID = targetID
			sc.byTarget[targetID] = sessionID
		}
		return existing
	}
	ps := &singleTabPageSession{
		sessionID: sessionID,
		targetID:  targetID,
	}
	sc.bySession[sessionID] = ps
	if targetID != "" {
		sc.byTarget[targetID] = sessionID
	}
	return ps
}

func (sc *singleTabConn) unregisterSession(sessionID, targetID string) {
	sc.sessionsMu.Lock()
	defer sc.sessionsMu.Unlock()
	if sessionID != "" {
		if ps, ok := sc.bySession[sessionID]; ok {
			if ps.targetID != "" {
				delete(sc.byTarget, ps.targetID)
			}
			delete(sc.bySession, sessionID)
		}
	}
	if targetID != "" {
		if sid, ok := sc.byTarget[targetID]; ok {
			delete(sc.bySession, sid)
			delete(sc.byTarget, targetID)
		}
	}
}

func (sc *singleTabConn) sessionForTarget(targetID string) *singleTabPageSession {
	sc.sessionsMu.Lock()
	defer sc.sessionsMu.Unlock()
	sid, ok := sc.byTarget[targetID]
	if !ok {
		return nil
	}
	return sc.bySession[sid]
}

func (sc *singleTabConn) snapshotPageSessions() []*singleTabPageSession {
	sc.sessionsMu.Lock()
	defer sc.sessionsMu.Unlock()
	out := make([]*singleTabPageSession, 0, len(sc.bySession))
	for _, ps := range sc.bySession {
		out = append(out, ps)
	}
	return out
}

func (sc *singleTabConn) armPageSession(ctx context.Context, ps *singleTabPageSession) error {
	if ps == nil || strings.TrimSpace(ps.sessionID) == "" {
		return nil
	}
	sc.armMu.Lock()
	defer sc.armMu.Unlock()

	sid := ps.sessionID
	script := SingleTabInterceptScript()

	_ = sc.callRPC(ctx, sid, "Page.enable", nil, nil)
	_ = sc.callRPC(ctx, sid, "Runtime.enable", nil, nil)
	_ = sc.callRPC(ctx, sid, "Runtime.addBinding", map[string]any{
		"name": SingleTabNavigateBindingName,
	}, nil)

	if !ps.armed || ps.scriptID == "" {
		var addRes struct {
			Identifier string `json:"identifier"`
		}
		if err := sc.callRPC(ctx, sid, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
			"source": script,
		}, &addRes); err != nil {
			if sc.isClosed() {
				return err
			}
		} else {
			ps.scriptID = strings.TrimSpace(addRes.Identifier)
			ps.armed = true
		}
	}

	_ = sc.callRPC(ctx, sid, "Runtime.evaluate", map[string]any{
		"expression": script,
		"silent":     true,
	}, nil)
	return nil
}

func (sc *singleTabConn) ensureTargetAttachedAndArmed(ctx context.Context, targetID string) {
	if strings.TrimSpace(targetID) == "" {
		return
	}
	ps := sc.sessionForTarget(targetID)
	if ps == nil {
		var attachRes struct {
			SessionID string `json:"sessionId"`
		}
		if err := sc.callRPC(ctx, "", "Target.attachToTarget", map[string]any{
			"targetId": targetID,
			"flatten":  true,
		}, &attachRes); err == nil && strings.TrimSpace(attachRes.SessionID) != "" {
			ps = sc.registerPageSession(attachRes.SessionID, targetID)
		}
	}
	if ps != nil {
		_ = sc.armPageSession(ctx, ps)
	}
}

func (sc *singleTabConn) disarmAllPages(ctx context.Context) {
	sc.armMu.Lock()
	defer sc.armMu.Unlock()

	const disableExpr = `try{window.__angeSingleTabDisabled=true;}catch(_e){}`
	for _, ps := range sc.snapshotPageSessions() {
		if ps == nil || strings.TrimSpace(ps.sessionID) == "" {
			continue
		}
		if ps.scriptID != "" {
			_ = sc.callRPC(ctx, ps.sessionID, "Page.removeScriptToEvaluateOnNewDocument", map[string]any{
				"identifier": ps.scriptID,
			}, nil)
			ps.scriptID = ""
		}
		ps.armed = false
		_ = sc.callRPC(ctx, ps.sessionID, "Runtime.evaluate", map[string]any{
			"expression": disableExpr,
			"silent":     true,
		}, nil)
		_ = sc.callRPC(ctx, ps.sessionID, "Runtime.removeBinding", map[string]any{
			"name": SingleTabNavigateBindingName,
		}, nil)
	}
}

func (sc *singleTabConn) navigatePrimaryAndActivate(ctx context.Context, primaryID, targetURL string) {
	if strings.TrimSpace(primaryID) == "" || strings.TrimSpace(targetURL) == "" {
		return
	}
	navigated := false
	if ps := sc.sessionForTarget(primaryID); ps != nil && ps.sessionID != "" {
		if err := sc.callRPC(ctx, ps.sessionID, "Page.navigate", map[string]any{"url": targetURL}, nil); err == nil {
			navigated = true
			_ = sc.callRPC(ctx, ps.sessionID, "Page.bringToFront", nil, nil)
		}
	}
	if !navigated && sc.guard != nil && sc.guard.client != nil {
		_ = sc.guard.client.NavigateTab(ctx, primaryID, targetURL)
	}
	_ = sc.callRPC(ctx, "", "Target.activateTarget", map[string]any{"targetId": primaryID}, nil)
}

func (sc *singleTabConn) closeExtraTarget(ctx context.Context, extraID, primaryID string) {
	if strings.TrimSpace(extraID) == "" {
		return
	}
	if err := sc.callRPC(ctx, "", "Target.closeTarget", map[string]any{"targetId": extraID}, nil); err != nil && sc.guard != nil && sc.guard.client != nil {
		_ = sc.guard.client.CloseTab(ctx, extraID)
	}
	if strings.TrimSpace(primaryID) != "" && primaryID != extraID {
		_ = sc.callRPC(ctx, "", "Target.activateTarget", map[string]any{"targetId": primaryID}, nil)
	}
}

func (sc *singleTabConn) eventLoop() {
	for {
		ev, ok := sc.events.pop()
		if !ok {
			return
		}
		if sc.guard == nil || !sc.guard.isEnabled() {
			continue
		}

		switch ev.method {
		case "Target.targetCreated", "Target.targetInfoChanged":
			var payload struct {
				TargetInfo singleTabTargetInfo `json:"targetInfo"`
			}
			if err := json.Unmarshal(ev.params, &payload); err == nil {
				sc.guard.handleTargetEvent(sc, payload.TargetInfo)
			}

		case "Target.attachedToTarget":
			var payload struct {
				SessionID          string              `json:"sessionId"`
				WaitingForDebugger bool                `json:"waitingForDebugger"`
				TargetInfo         singleTabTargetInfo `json:"targetInfo"`
			}
			if err := json.Unmarshal(ev.params, &payload); err != nil || strings.TrimSpace(payload.SessionID) == "" {
				continue
			}
			opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if payload.TargetInfo.Type != "page" || !sc.guard.isDefaultBrowserContext(payload.TargetInfo.BrowserContextID) {
				if payload.WaitingForDebugger {
					_ = sc.callRPC(opCtx, payload.SessionID, "Runtime.runIfWaitingForDebugger", nil, nil)
				}
				cancel()
				continue
			}
			ps := sc.registerPageSession(payload.SessionID, payload.TargetInfo.TargetID)
			shouldArm := sc.guard.shouldArmAttachedTarget(payload.TargetInfo)
			if shouldArm {
				_ = sc.armPageSession(opCtx, ps)
			}
			if payload.WaitingForDebugger {
				_ = sc.callRPC(opCtx, payload.SessionID, "Runtime.runIfWaitingForDebugger", nil, nil)
			}
			cancel()
			sc.guard.handleTargetEvent(sc, payload.TargetInfo)

		case "Target.detachedFromTarget":
			var payload struct {
				SessionID string `json:"sessionId"`
				TargetID  string `json:"targetId"`
			}
			if err := json.Unmarshal(ev.params, &payload); err == nil {
				sc.unregisterSession(payload.SessionID, payload.TargetID)
			}

		case "Target.targetDestroyed":
			var payload struct {
				TargetID string `json:"targetId"`
			}
			if err := json.Unmarshal(ev.params, &payload); err == nil && strings.TrimSpace(payload.TargetID) != "" {
				sc.unregisterSession("", payload.TargetID)
				sc.guard.handleTargetDestroyed(sc, payload.TargetID)
			}

		case "Runtime.bindingCalled":
			var payload struct {
				Name    string `json:"name"`
				Payload string `json:"payload"`
			}
			if err := json.Unmarshal(ev.params, &payload); err != nil || payload.Name != SingleTabNavigateBindingName {
				continue
			}
			var navReq struct {
				URL string `json:"url"`
			}
			if json.Unmarshal([]byte(strings.TrimSpace(payload.Payload)), &navReq) != nil {
				continue
			}
			cleanURL := strings.TrimSpace(navReq.URL)
			if !isTransferableSingleTabURL(cleanURL) {
				continue
			}
			primaryID := sc.guard.PrimaryTarget()
			if primaryID != "" {
				opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				sc.navigatePrimaryAndActivate(opCtx, primaryID, cleanURL)
				cancel()
			}
		}
	}
}

// SingleTabGuard enforces strict Single-Tab Mode (Scheme A) per workspace Chrome container:
//  1. Injects SingleTabInterceptScript into the primary tab (and any promoted replacement tab) via CDP.
//  2. Converges stock extra tabs immediately on hot-enable, retaining the active foreground tab.
//  3. Redirects native new-tab URLs (context-menu open, chrome://settings, etc.) into the primary tab and closes the extra tab.
//  4. Closes blank Ctrl+T / '+' tabs after a short observation window without disturbing the primary tab.
//  5. Strictly exempts non-default BrowserContext targets (incognito probes), internal/0px /blank targets, and managed transitions.
type SingleTabGuard struct {
	client             *Client
	reconnectBaseDelay time.Duration

	opMu sync.Mutex

	stateMu           sync.RWMutex
	enabled           bool
	suspended         bool
	closed            bool
	reconnecting      bool
	observationWindow time.Duration
	activeConn        *singleTabConn
	stopCh            chan struct{}

	targetMu                sync.Mutex
	primaryTargetID         string
	hasDefaultContextID     bool
	defaultBrowserContextID string
	nonDefaultContexts      map[string]struct{}
	trackedTargets          map[string]*singleTabObservedTarget
	tempExemptUntil         map[string]time.Time
	transitions             map[uint64]time.Time
	nextTransitionID        uint64
}

// NewSingleTabGuard constructs a SingleTabGuard bound to client.
func NewSingleTabGuard(client *Client) *SingleTabGuard {
	return &SingleTabGuard{
		client:             client,
		reconnectBaseDelay: defaultReconnectBaseDelay,
		observationWindow:  defaultSingleTabObservationWindow,
		stopCh:             make(chan struct{}),
		nonDefaultContexts: make(map[string]struct{}),
		trackedTargets:     make(map[string]*singleTabObservedTarget),
		tempExemptUntil:    make(map[string]time.Time),
		transitions:        make(map[uint64]time.Time),
	}
}

// SetObservationWindow overrides the blank-tab observation window duration (default 180ms; useful in unit tests).
func (g *SingleTabGuard) SetObservationWindow(d time.Duration) {
	g.stateMu.Lock()
	if d > 0 {
		g.observationWindow = d
	}
	g.stateMu.Unlock()
}

func (g *SingleTabGuard) getObservationWindow() time.Duration {
	g.stateMu.RLock()
	d := g.observationWindow
	g.stateMu.RUnlock()
	if d <= 0 {
		return defaultSingleTabObservationWindow
	}
	return d
}

func (g *SingleTabGuard) isEnabled() bool {
	g.stateMu.RLock()
	ok := g.enabled && !g.suspended && !g.closed
	g.stateMu.RUnlock()
	return ok
}

// IsActive reports whether the guard is currently enabled and backed by a live Browser-level CDP WebSocket.
func (g *SingleTabGuard) IsActive() bool {
	g.stateMu.RLock()
	defer g.stateMu.RUnlock()
	return g.enabled && !g.suspended && !g.closed && g.activeConn != nil && !g.activeConn.isClosed()
}

// PrimaryTarget returns the targetId of the currently protected unique primary tab.
func (g *SingleTabGuard) PrimaryTarget() string {
	g.targetMu.Lock()
	id := g.primaryTargetID
	g.targetMu.Unlock()
	return id
}

// SetPrimaryTarget updates the preferred/active unique primary tab targetId and cancels any pending close timer on it.
func (g *SingleTabGuard) SetPrimaryTarget(tabID string) {
	tid := strings.TrimSpace(tabID)
	if tid == "" {
		return
	}
	g.targetMu.Lock()
	g.primaryTargetID = tid
	if obs, ok := g.trackedTargets[tid]; ok && obs != nil {
		if obs.obsTimer != nil {
			obs.obsTimer.Stop()
			obs.obsTimer = nil
		}
		obs.closing = false
	}
	g.targetMu.Unlock()

	g.stateMu.RLock()
	conn := g.activeConn
	enabled := g.enabled && !g.suspended && !g.closed
	g.stateMu.RUnlock()
	if enabled && conn != nil && !conn.isClosed() {
		go func() {
			opCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			conn.ensureTargetAttachedAndArmed(opCtx, tid)
			cancel()
		}()
	}
}

// BeginManagedTransition temporarily pauses automatic extra-target closing for internal self-healing
// (e.g. ReloadWorkspace detached-page replacement or shell_tabs placeholder transitions).
func (g *SingleTabGuard) BeginManagedTransition(ttl time.Duration) func() {
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	g.targetMu.Lock()
	g.nextTransitionID++
	id := g.nextTransitionID
	g.transitions[id] = time.Now().Add(ttl)
	g.targetMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			g.targetMu.Lock()
			delete(g.transitions, id)
			g.targetMu.Unlock()
		})
	}
}

// AllowTemporaryTarget exempts a specific internal targetID from automatic single-tab closure for ttl.
func (g *SingleTabGuard) AllowTemporaryTarget(targetID string, ttl time.Duration) {
	tid := strings.TrimSpace(targetID)
	if tid == "" {
		return
	}
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	g.targetMu.Lock()
	g.tempExemptUntil[tid] = time.Now().Add(ttl)
	if obs, ok := g.trackedTargets[tid]; ok && obs != nil && obs.obsTimer != nil {
		obs.obsTimer.Stop()
		obs.obsTimer = nil
	}
	g.targetMu.Unlock()
}

func (g *SingleTabGuard) isExemptOrInTransitionLocked(targetID string, now time.Time) bool {
	for id, exp := range g.transitions {
		if now.Before(exp) {
			return true
		}
		delete(g.transitions, id)
	}
	if targetID != "" {
		if exp, ok := g.tempExemptUntil[targetID]; ok {
			if now.Before(exp) {
				return true
			}
			delete(g.tempExemptUntil, targetID)
		}
	}
	return false
}

func (g *SingleTabGuard) isDefaultBrowserContextLocked(ctxID string) bool {
	c := strings.TrimSpace(ctxID)
	if c != "" {
		if g.client != nil && g.client.isEphemeralBrowserContext(c) {
			return false
		}
		if _, nonDef := g.nonDefaultContexts[c]; nonDef {
			return false
		}
	}
	if g.hasDefaultContextID {
		return c == "" || c == g.defaultBrowserContextID
	}
	return true
}

func (g *SingleTabGuard) isDefaultBrowserContext(ctxID string) bool {
	g.targetMu.Lock()
	ok := g.isDefaultBrowserContextLocked(ctxID)
	g.targetMu.Unlock()
	return ok
}

func (g *SingleTabGuard) shouldArmAttachedTarget(info singleTabTargetInfo) bool {
	if info.Type != "page" || isIgnoredInternalSingleTabURL(info.URL) {
		return false
	}
	g.targetMu.Lock()
	defer g.targetMu.Unlock()
	if !g.isDefaultBrowserContextLocked(info.BrowserContextID) {
		return false
	}
	if g.primaryTargetID == "" {
		if !IsExtensionAutoOnboardingURL(info.URL) {
			g.primaryTargetID = info.TargetID
			return true
		}
		return false
	}
	return info.TargetID == g.primaryTargetID
}

func (g *SingleTabGuard) clearAllObservationTimersLocked() {
	for _, obs := range g.trackedTargets {
		if obs != nil && obs.obsTimer != nil {
			obs.obsTimer.Stop()
			obs.obsTimer = nil
		}
	}
	clear(g.trackedTargets)
}

// Enable activates strict Single-Tab Mode on the workspace Chrome instance, retaining the active foreground tab
// (or preferredPrimaryTabID when present) and immediately closing all extra stock tabs.
func (g *SingleTabGuard) Enable(ctx context.Context, preferredPrimaryTabID string) error {
	g.opMu.Lock()
	defer g.opMu.Unlock()

	pref := strings.TrimSpace(preferredPrimaryTabID)

	g.stateMu.Lock()
	if g.closed {
		g.stateMu.Unlock()
		return errors.New("cdp single tab guard is closed")
	}
	alreadyActive := g.enabled && !g.suspended && g.activeConn != nil && !g.activeConn.isClosed()
	conn := g.activeConn
	g.enabled = true
	g.suspended = false
	g.stateMu.Unlock()

	if pref != "" {
		g.targetMu.Lock()
		g.primaryTargetID = pref
		g.targetMu.Unlock()
	}

	if alreadyActive && conn != nil {
		g.convergeExistingTargets(ctx, conn, pref)
		return nil
	}

	if _, err := g.connectAndBootstrapLocked(ctx, pref); err != nil {
		g.scheduleReconnectIfNeeded()
		return err
	}
	return nil
}

// Disable disarms SingleTabInterceptScript across attached pages, stops pending observation timers,
// and closes the Browser-level CDP WebSocket.
func (g *SingleTabGuard) Disable() {
	g.opMu.Lock()
	defer g.opMu.Unlock()

	g.stateMu.Lock()
	g.enabled = false
	g.suspended = false
	conn := g.activeConn
	g.activeConn = nil
	g.stateMu.Unlock()

	g.targetMu.Lock()
	g.clearAllObservationTimersLocked()
	g.primaryTargetID = ""
	g.targetMu.Unlock()

	if conn != nil && !conn.isClosed() {
		dCtx, cancel := context.WithTimeout(context.Background(), defaultSingleTabDisarmTimeout)
		conn.disarmAllPages(dCtx)
		cancel()
		conn.closeWithError(errors.New("single tab guard disabled"), false)
	}
}

// Suspend drops the active Browser-level CDP socket without sending disarm RPCs (used before container sleep/Browser.close).
func (g *SingleTabGuard) Suspend() {
	g.opMu.Lock()
	defer g.opMu.Unlock()

	g.stateMu.Lock()
	if g.closed {
		g.stateMu.Unlock()
		return
	}
	g.suspended = true
	conn := g.activeConn
	g.activeConn = nil
	g.stateMu.Unlock()

	g.targetMu.Lock()
	g.clearAllObservationTimersLocked()
	g.primaryTargetID = ""
	clear(g.transitions)
	clear(g.tempExemptUntil)
	g.targetMu.Unlock()

	if conn != nil {
		conn.closeWithError(errors.New("single tab guard suspended"), false)
	}
}

// Close permanently shuts down the guard and releases its Browser-level CDP WebSocket.
func (g *SingleTabGuard) Close() {
	g.stateMu.Lock()
	if g.closed {
		g.stateMu.Unlock()
		return
	}
	g.closed = true
	g.enabled = false
	g.suspended = true
	conn := g.activeConn
	g.activeConn = nil
	close(g.stopCh)
	g.stateMu.Unlock()

	g.targetMu.Lock()
	g.clearAllObservationTimersLocked()
	g.targetMu.Unlock()

	if conn != nil {
		conn.closeWithError(errors.New("single tab guard closed"), false)
	}
}

func (g *SingleTabGuard) connectAndBootstrapLocked(ctx context.Context, preferredPrimaryID string) (*singleTabConn, error) {
	if g.client == nil {
		return nil, errors.New("cdp client is nil")
	}
	ver, err := g.client.BrowserVersion(ctx)
	if err != nil {
		return nil, err
	}
	if ver.WebSocketDebuggerURL == "" {
		return nil, errors.New("cdp /json/version missing webSocketDebuggerUrl")
	}

	ws, err := g.client.dialCDPWS(ctx, ver.WebSocketDebuggerURL)
	if err != nil {
		return nil, err
	}
	_ = ws.setDeadline(time.Time{})

	// Browser context IDs belong to one Chrome process. Rediscover them on
	// every connection, including wakeups and unexpected container restarts.
	g.targetMu.Lock()
	g.clearAllObservationTimersLocked()
	g.hasDefaultContextID = false
	g.defaultBrowserContextID = ""
	clear(g.nonDefaultContexts)
	g.targetMu.Unlock()

	sc := newSingleTabConn(g, ws)

	g.stateMu.Lock()
	if g.closed || g.suspended || !g.enabled {
		g.stateMu.Unlock()
		sc.closeWithError(errors.New("single tab guard disabled or closed during dial"), false)
		return nil, errors.New("cdp single tab guard disabled or closed")
	}
	old := g.activeConn
	g.activeConn = sc
	g.stateMu.Unlock()

	if old != nil && old != sc {
		old.closeWithError(errors.New("superseded by new single tab guard connection"), false)
	}

	var ctxsRes struct {
		BrowserContextIDs []string `json:"browserContextIds"`
	}
	if err := sc.callRPC(ctx, "", "Target.getBrowserContexts", nil, &ctxsRes); err == nil {
		g.targetMu.Lock()
		clear(g.nonDefaultContexts)
		for _, cid := range ctxsRes.BrowserContextIDs {
			if clean := strings.TrimSpace(cid); clean != "" {
				g.nonDefaultContexts[clean] = struct{}{}
			}
		}
		g.targetMu.Unlock()
	}

	_ = sc.callRPC(ctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil)
	if err := sc.callRPC(ctx, "", "Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, nil); err != nil {
		sc.closeWithError(err, false)
		g.clearConnIfMatch(sc)
		return nil, err
	}

	g.convergeExistingTargets(ctx, sc, preferredPrimaryID)
	return sc, nil
}

func (g *SingleTabGuard) convergeExistingTargets(ctx context.Context, sc *singleTabConn, preferredPrimaryID string) {
	if sc == nil || sc.isClosed() {
		return
	}
	var targetsRes struct {
		TargetInfos []singleTabTargetInfo `json:"targetInfos"`
	}
	if err := sc.callRPC(ctx, "", "Target.getTargets", nil, &targetsRes); err != nil {
		return
	}

	// Query /json/list (MRU order: pages[0] is Chrome's active foreground tab) to choose the best foreground tab when no explicit preferred ID is set.
	mruPages, _ := g.client.listPages(ctx)

	now := time.Now()
	g.targetMu.Lock()
	// Learn default BrowserContext ID from existing non-ephemeral page targets if not yet set.
	if !g.hasDefaultContextID {
		for _, t := range targetsRes.TargetInfos {
			if t.Type != "page" {
				continue
			}
			cid := strings.TrimSpace(t.BrowserContextID)
			if cid != "" && ((g.client != nil && g.client.isEphemeralBrowserContext(cid)) || g.hasNonDefaultContextLocked(cid)) {
				continue
			}
			g.defaultBrowserContextID = cid
			g.hasDefaultContextID = true
			break
		}
	}

	candidates := make([]singleTabTargetInfo, 0, len(targetsRes.TargetInfos))
	candByID := make(map[string]singleTabTargetInfo, len(targetsRes.TargetInfos))
	var appBlankFallbacks []singleTabTargetInfo
	for _, t := range targetsRes.TargetInfos {
		if t.Type != "page" || strings.TrimSpace(t.TargetID) == "" {
			continue
		}
		if !g.isDefaultBrowserContextLocked(t.BrowserContextID) {
			continue
		}
		if IsAppLauncherBlankURL(t.URL) {
			appBlankFallbacks = append(appBlankFallbacks, t)
			continue
		}
		if isIgnoredInternalSingleTabURL(t.URL) {
			continue
		}
		candidates = append(candidates, t)
		candByID[t.TargetID] = t
	}

	wantPref := strings.TrimSpace(preferredPrimaryID)
	if wantPref == "" {
		wantPref = g.primaryTargetID
	}

	chosenID := ""
	if wantPref != "" {
		if _, ok := candByID[wantPref]; ok {
			chosenID = wantPref
		} else {
			for _, ab := range appBlankFallbacks {
				if ab.TargetID == wantPref {
					chosenID = wantPref
					break
				}
			}
		}
	}
	if chosenID == "" && len(mruPages) > 0 {
		filteredMRU := make([]cdpTarget, 0, len(mruPages))
		for _, p := range mruPages {
			if _, ok := candByID[p.ID]; ok && !IsExtensionAutoOnboardingURL(p.URL) {
				filteredMRU = append(filteredMRU, p)
			}
		}
		if chosen := selectReloadPageTarget(filteredMRU, ""); chosen != nil {
			chosenID = chosen.ID
		}
	}
	if chosenID == "" {
		for _, c := range candidates {
			if !IsExtensionAutoOnboardingURL(c.URL) {
				chosenID = c.TargetID
				break
			}
		}
	}
	if chosenID == "" && len(candidates) > 0 {
		chosenID = candidates[0].TargetID
	}
	if chosenID == "" && len(appBlankFallbacks) > 0 {
		chosenID = appBlankFallbacks[0].TargetID
	}

	g.primaryTargetID = chosenID
	inTransition := g.isExemptOrInTransitionLocked("", now)
	toClose := make([]string, 0, len(candidates))
	if !inTransition && chosenID != "" {
		for _, c := range candidates {
			if c.TargetID == chosenID || g.isExemptOrInTransitionLocked(c.TargetID, now) {
				continue
			}
			if obs, ok := g.trackedTargets[c.TargetID]; ok && obs != nil && obs.obsTimer != nil {
				obs.obsTimer.Stop()
				obs.obsTimer = nil
			}
			delete(g.trackedTargets, c.TargetID)
			toClose = append(toClose, c.TargetID)
		}
	}
	if chosenID != "" {
		g.trackedTargets[chosenID] = &singleTabObservedTarget{
			targetID: chosenID,
			url:      candByID[chosenID].URL,
		}
	}
	g.targetMu.Unlock()

	if chosenID != "" {
		sc.ensureTargetAttachedAndArmed(ctx, chosenID)
	}
	for _, extraID := range toClose {
		sc.closeExtraTarget(ctx, extraID, chosenID)
	}
	if chosenID != "" && len(toClose) > 0 {
		_ = sc.callRPC(ctx, "", "Target.activateTarget", map[string]any{"targetId": chosenID}, nil)
	}
}

func (g *SingleTabGuard) hasNonDefaultContextLocked(cid string) bool {
	_, ok := g.nonDefaultContexts[cid]
	return ok
}

func (g *SingleTabGuard) handleTargetEvent(sc *singleTabConn, info singleTabTargetInfo) {
	tid := strings.TrimSpace(info.TargetID)
	if tid == "" || info.Type != "page" {
		return
	}

	now := time.Now()
	obsWin := g.getObservationWindow()

	type actionKind int
	const (
		actNone actionKind = iota
		actArmPrimary
		actCloseOnly
		actTransferAndClose
	)

	var (
		act         actionKind
		primaryID   string
		transferURL string
	)

	g.targetMu.Lock()
	if !g.isDefaultBrowserContextLocked(info.BrowserContextID) {
		g.targetMu.Unlock()
		return
	}
	if !g.hasDefaultContextID {
		g.defaultBrowserContextID = strings.TrimSpace(info.BrowserContextID)
		g.hasDefaultContextID = true
	}

	if isIgnoredInternalSingleTabURL(info.URL) || g.isExemptOrInTransitionLocked(tid, now) {
		if obs, ok := g.trackedTargets[tid]; ok && obs != nil && obs.obsTimer != nil {
			obs.obsTimer.Stop()
			obs.obsTimer = nil
		}
		g.targetMu.Unlock()
		return
	}

	obs, exists := g.trackedTargets[tid]
	if !exists {
		obs = &singleTabObservedTarget{
			targetID:         tid,
			url:              info.URL,
			browserContextID: info.BrowserContextID,
		}
		g.trackedTargets[tid] = obs
	} else {
		if info.URL != "" {
			obs.url = info.URL
		}
	}

	if obs.closing {
		g.targetMu.Unlock()
		return
	}

	if g.primaryTargetID == "" {
		if IsExtensionAutoOnboardingURL(info.URL) {
			obs.closing = true
			act = actCloseOnly
		} else {
			g.primaryTargetID = tid
			if obs.obsTimer != nil {
				obs.obsTimer.Stop()
				obs.obsTimer = nil
			}
			primaryID = tid
			act = actArmPrimary
		}
		g.targetMu.Unlock()
	} else if tid == g.primaryTargetID {
		if obs.obsTimer != nil {
			obs.obsTimer.Stop()
			obs.obsTimer = nil
		}
		primaryID = tid
		act = actArmPrimary
		g.targetMu.Unlock()
	} else {
		primaryID = g.primaryTargetID
		curURL := strings.TrimSpace(obs.url)
		switch {
		case IsExtensionAutoOnboardingURL(curURL):
			if obs.obsTimer != nil {
				obs.obsTimer.Stop()
				obs.obsTimer = nil
			}
			obs.closing = true
			act = actCloseOnly
		case isTransferableSingleTabURL(curURL):
			if obs.obsTimer != nil {
				obs.obsTimer.Stop()
				obs.obsTimer = nil
			}
			obs.closing = true
			transferURL = curURL
			act = actTransferAndClose
		case isBlankOrNewTabSingleTabURL(curURL):
			if obs.obsTimer == nil {
				obs.obsTimer = time.AfterFunc(obsWin, func() {
					g.onObservationExpired(sc, tid)
				})
			}
		}
		g.targetMu.Unlock()
	}

	if act == actNone || sc == nil || sc.isClosed() || !g.isEnabled() {
		return
	}

	opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	switch act {
	case actArmPrimary:
		sc.ensureTargetAttachedAndArmed(opCtx, primaryID)
	case actCloseOnly:
		sc.closeExtraTarget(opCtx, tid, primaryID)
	case actTransferAndClose:
		sc.navigatePrimaryAndActivate(opCtx, primaryID, transferURL)
		sc.closeExtraTarget(opCtx, tid, primaryID)
	}
}

func (g *SingleTabGuard) onObservationExpired(sc *singleTabConn, targetID string) {
	if sc == nil || sc.isClosed() || !g.isEnabled() {
		return
	}

	now := time.Now()
	var (
		promoteToPrimary bool
		shouldClose      bool
		primaryID        string
		transferURL      string
	)

	g.targetMu.Lock()
	obs, ok := g.trackedTargets[targetID]
	if !ok || obs == nil || obs.closing {
		g.targetMu.Unlock()
		return
	}
	obs.obsTimer = nil

	if g.isExemptOrInTransitionLocked(targetID, now) || isIgnoredInternalSingleTabURL(obs.url) {
		g.targetMu.Unlock()
		return
	}

	if g.primaryTargetID == "" || g.primaryTargetID == targetID {
		g.primaryTargetID = targetID
		promoteToPrimary = true
	} else {
		obs.closing = true
		shouldClose = true
		primaryID = g.primaryTargetID
		if isTransferableSingleTabURL(obs.url) {
			transferURL = strings.TrimSpace(obs.url)
		}
	}
	g.targetMu.Unlock()

	opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if promoteToPrimary {
		sc.ensureTargetAttachedAndArmed(opCtx, targetID)
		return
	}
	if shouldClose {
		if transferURL != "" {
			sc.navigatePrimaryAndActivate(opCtx, primaryID, transferURL)
		}
		sc.closeExtraTarget(opCtx, targetID, primaryID)
	}
}

func (g *SingleTabGuard) handleTargetDestroyed(sc *singleTabConn, targetID string) {
	var promotedID string

	g.targetMu.Lock()
	if obs, ok := g.trackedTargets[targetID]; ok && obs != nil && obs.obsTimer != nil {
		obs.obsTimer.Stop()
		obs.obsTimer = nil
	}
	delete(g.trackedTargets, targetID)
	delete(g.tempExemptUntil, targetID)

	if g.primaryTargetID == targetID {
		g.primaryTargetID = ""
		for candID, cand := range g.trackedTargets {
			if cand == nil || cand.closing || IsExtensionAutoOnboardingURL(cand.url) || isIgnoredInternalSingleTabURL(cand.url) {
				continue
			}
			if cand.obsTimer != nil {
				cand.obsTimer.Stop()
				cand.obsTimer = nil
			}
			g.primaryTargetID = candID
			promotedID = candID
			break
		}
	}
	g.targetMu.Unlock()

	if promotedID != "" && sc != nil && !sc.isClosed() && g.isEnabled() {
		opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		sc.ensureTargetAttachedAndArmed(opCtx, promotedID)
		cancel()
	}
}

func (g *SingleTabGuard) clearConnIfMatch(sc *singleTabConn) {
	g.stateMu.Lock()
	if g.activeConn == sc {
		g.activeConn = nil
	}
	g.stateMu.Unlock()
}

func (g *SingleTabGuard) onConnUnexpectedClose(sc *singleTabConn) {
	g.stateMu.Lock()
	if g.activeConn == sc {
		g.activeConn = nil
	}
	shouldReconnect := g.enabled && !g.suspended && !g.closed
	g.stateMu.Unlock()

	if shouldReconnect {
		g.scheduleReconnectIfNeeded()
	}
}

func (g *SingleTabGuard) scheduleReconnectIfNeeded() {
	g.stateMu.Lock()
	if g.closed || g.suspended || !g.enabled || g.reconnecting {
		g.stateMu.Unlock()
		return
	}
	g.reconnecting = true
	baseDelay := g.reconnectBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultReconnectBaseDelay
	}
	stopCh := g.stopCh
	g.stateMu.Unlock()

	go func() {
		delay := baseDelay
		for {
			timer := time.NewTimer(delay)
			select {
			case <-stopCh:
				timer.Stop()
				g.stateMu.Lock()
				g.reconnecting = false
				g.stateMu.Unlock()
				return
			case <-timer.C:
			}

			g.stateMu.RLock()
			stillWanted := g.enabled && !g.suspended && !g.closed
			alreadyAlive := g.activeConn != nil && !g.activeConn.isClosed()
			g.stateMu.RUnlock()
			if !stillWanted || alreadyAlive {
				g.stateMu.Lock()
				g.reconnecting = false
				g.stateMu.Unlock()
				return
			}

			rCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			g.opMu.Lock()
			var err error
			if g.isEnabled() && !g.IsActive() {
				_, err = g.connectAndBootstrapLocked(rCtx, g.PrimaryTarget())
			}
			g.opMu.Unlock()
			cancel()

			if err == nil {
				g.stateMu.Lock()
				g.reconnecting = false
				g.stateMu.Unlock()
				return
			}
			delay *= 2
			if delay > maxReconnectDelay {
				delay = maxReconnectDelay
			}
		}
	}()
}
