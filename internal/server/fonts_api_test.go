package server

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/fonts"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

type syntheticNameRec struct {
	platformID uint16
	encodingID uint16
	languageID uint16
	nameID     uint16
	text       string
	utf16BE    bool
}

func buildTestNameTable(recs []syntheticNameRec) []byte {
	type encRec struct {
		syntheticNameRec
		raw    []byte
		offset uint16
	}
	encoded := make([]encRec, 0, len(recs))
	var storage []byte
	for _, r := range recs {
		var b []byte
		if r.utf16BE {
			u16 := utf16.Encode([]rune(r.text))
			b = make([]byte, len(u16)*2)
			for i, v := range u16 {
				binary.BigEndian.PutUint16(b[i*2:], v)
			}
		} else {
			b = []byte(r.text)
		}
		off := uint16(len(storage))
		storage = append(storage, b...)
		encoded = append(encoded, encRec{
			syntheticNameRec: r,
			raw:              b,
			offset:           off,
		})
	}

	headerLen := 6 + len(encoded)*12
	out := make([]byte, headerLen+len(storage))
	binary.BigEndian.PutUint16(out[0:2], 0)
	binary.BigEndian.PutUint16(out[2:4], uint16(len(encoded)))
	binary.BigEndian.PutUint16(out[4:6], uint16(headerLen))
	for i, er := range encoded {
		base := 6 + i*12
		binary.BigEndian.PutUint16(out[base+0:base+2], er.platformID)
		binary.BigEndian.PutUint16(out[base+2:base+4], er.encodingID)
		binary.BigEndian.PutUint16(out[base+4:base+6], er.languageID)
		binary.BigEndian.PutUint16(out[base+6:base+8], er.nameID)
		binary.BigEndian.PutUint16(out[base+8:base+10], uint16(len(er.raw)))
		binary.BigEndian.PutUint16(out[base+10:base+12], er.offset)
	}
	copy(out[headerLen:], storage)
	return out
}

func buildTestSFNT(magic string, recs []syntheticNameRec) []byte {
	nameBytes := buildTestNameTable(recs)
	headBytes := make([]byte, 16)
	tableOffsetHead := uint32(12 + 2*16)
	tableOffsetName := tableOffsetHead + uint32(len(headBytes))

	out := make([]byte, int(tableOffsetName)+len(nameBytes))
	copy(out[0:4], []byte(magic))
	binary.BigEndian.PutUint16(out[4:6], 2)
	copy(out[12:16], []byte("head"))
	binary.BigEndian.PutUint32(out[20:24], tableOffsetHead)
	binary.BigEndian.PutUint32(out[24:28], uint32(len(headBytes)))
	copy(out[28:32], []byte("name"))
	binary.BigEndian.PutUint32(out[36:40], tableOffsetName)
	binary.BigEndian.PutUint32(out[40:44], uint32(len(nameBytes)))
	copy(out[tableOffsetHead:tableOffsetName], headBytes)
	copy(out[tableOffsetName:], nameBytes)
	return out
}

func buildTestTTC(faces [][]syntheticNameRec) []byte {
	numFonts := len(faces)
	headerLen := 12 + numFonts*4
	faceBlobs := make([][]byte, numFonts)
	totalLen := headerLen
	for i, recs := range faces {
		b := buildTestSFNT("\x00\x01\x00\x00", recs)
		faceBlobs[i] = b
		totalLen += len(b)
	}
	out := make([]byte, totalLen)
	copy(out[0:4], []byte("ttcf"))
	binary.BigEndian.PutUint16(out[4:6], 1)
	binary.BigEndian.PutUint16(out[6:8], 0)
	binary.BigEndian.PutUint32(out[8:12], uint32(numFonts))

	curOffset := headerLen
	for i, b := range faceBlobs {
		offPos := 12 + i*4
		binary.BigEndian.PutUint32(out[offPos:offPos+4], uint32(curOffset))
		// TTC table directory offsets are absolute offsets from byte 0 of the .ttc file.
		binary.BigEndian.PutUint32(b[20:24], binary.BigEndian.Uint32(b[20:24])+uint32(curOffset))
		binary.BigEndian.PutUint32(b[36:40], binary.BigEndian.Uint32(b[36:40])+uint32(curOffset))
		copy(out[curOffset:], b)
		curOffset += len(b)
	}
	return out
}

type zeroFillReader struct {
	prefix []byte
	pos    int64
	total  int64
}

func (z *zeroFillReader) Read(p []byte) (int, error) {
	if z.pos >= z.total {
		return 0, io.EOF
	}
	rem := z.total - z.pos
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n := 0
	if z.pos < int64(len(z.prefix)) {
		n = copy(p, z.prefix[z.pos:])
	}
	clear(p[n:])
	z.pos += int64(len(p))
	return len(p), nil
}

func newFontsTestServer(t *testing.T, stateless bool) (*Server, *store.Store, string, []*http.Cookie, string) {
	t.Helper()
	const (
		adminPass = "fonts-admin-pass-2026-Strong!"
		apiSecret = "agc_env_fonts_test_secret_2026"
	)

	mockDebuggerAddr := makeTestAddr("ws", "127.0.0.1:9222", "/devtools/browser/mock")
	upstream := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Browser":"Chrome/159.0","webSocketDebuggerUrl":"`+mockDebuggerAddr+`"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	ctrl := &fakeAppWindowTabController{
		fakeMediaGateTabController: fakeMediaGateTabController{
			fakeMediaTabController: fakeMediaTabController{
				fakeTabController: fakeTabController{
					tabs: []cdp.TabInfo{{ID: "tab_0", URL: "about:blank"}},
				},
			},
		},
		launcherReady: true,
	}

	fontsDir := filepath.Join(t.TempDir(), "shared-fonts")
	dataDir := ""
	if !stateless {
		dataDir = t.TempDir()
	}

	cfg := &config.Config{
		Listen:           "127.0.0.1:0",
		DataDir:          dataDir,
		FontsDir:         fontsDir,
		Driver:           config.DriverSelkies,
		UpstreamAddr:     upstream.HostPort,
		TargetContainer:  "chrome-fonts-test",
		APISecret:        apiSecret,
		InsecureCookie:   true,
		SessionTTL:       time.Hour,
		IdleTimeout:      15 * time.Minute,
		DisconnectGrace:  60 * time.Second,
		StopTimeout:      5 * time.Second,
		WakingTimeout:    5 * time.Second,
		KeepAliveMaxMin:  360,
		AllowPrivateURLs: true,
		DefaultUIMode:    config.UIModeImmersive,
		ChromePolicyDir:  t.TempDir(),
		BrowserTemplate:  config.DefaultBrowserTemplateConfig(),
	}

	pwdHash, err := auth.HashPassword(adminPass)
	if err != nil {
		t.Fatalf("auth.HashPassword: %v", err)
	}
	st, err := store.Open(store.Options{
		DataDir:              dataDir,
		Stateless:            stateless,
		EnvAPISecret:         cfg.APISecret,
		EnvStandalonePwdHash: pwdHash,
		FlushInterval:        time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	drv, err := driver.NewForEndpoint(config.DriverSelkies, upstream.HostPort, upstream.HostPort, "", "", upstream.Listener.DialContext)
	if err != nil {
		t.Fatalf("driver.NewForEndpoint: %v", err)
	}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	t.Cleanup(mgr.Close)
	px, err := proxy.New(drv, proxy.Hooks{Dial: upstream.Listener.DialContext})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Store:     st,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"password":"`+adminPass+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set(AdminCSRFHeader, "1")
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}

	return srv, st, fontsDir, loginRec.Result().Cookies(), apiSecret
}

func buildMultipartStream(fieldName, fileName string, fileReader io.Reader) (io.Reader, string) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()
	go func() {
		part, err := mw.CreateFormFile(fieldName, fileName)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, fileReader); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.CloseWithError(mw.Close())
	}()
	return pr, contentType
}

func TestFontsAdminAPISecurityStreamingUploadDeleteSettingsAndPerKeyScrollbar(t *testing.T) {
	// 0. Static Anti-OOM check: fonts_api.go MUST use r.MultipartReader() and NEVER call ParseMultipartForm
	fontsAPISrc, err := os.ReadFile("fonts_api.go")
	if err != nil {
		t.Fatalf("read fonts_api.go: %v", err)
	}
	if strings.Contains(string(fontsAPISrc), "ParseMultipartForm(") {
		t.Fatal("anti-OOM violation: fonts_api.go must NEVER call ParseMultipartForm")
	}
	if !strings.Contains(string(fontsAPISrc), "r.MultipartReader()") {
		t.Fatal("expected fonts_api.go to stream uploads via r.MultipartReader()")
	}

	srv, st, fontsDir, adminCookies, apiSecret := newFontsTestServer(t, false)

	// Seed a synthetic builtin HarmonyOS Sans SC font in builtin/
	if err := os.MkdirAll(filepath.Join(fontsDir, "builtin"), 0o755); err != nil {
		t.Fatalf("mkdir builtin: %v", err)
	}
	harmonyTTF := buildTestSFNT("\x00\x01\x00\x00", []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, text: "HarmonyOS Sans SC", utf16BE: true},
	})
	if err := os.WriteFile(filepath.Join(fontsDir, "builtin", "HarmonyOS_Sans_SC_Regular.ttf"), harmonyTTF, 0o644); err != nil {
		t.Fatalf("write builtin harmony ttf: %v", err)
	}

	// 1. Auth & CSRF boundaries
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/admin/api/fonts", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session, got %d", unauthRec.Code)
	}

	bearerReq := httptest.NewRequest(http.MethodGet, "/admin/api/fonts", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+apiSecret)
	bearerRec := httptest.NewRecorder()
	srv.ServeHTTP(bearerRec, bearerReq)
	if bearerRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for Bearer API key on /admin/api/fonts, got %d", bearerRec.Code)
	}

	noCSRFUpload := httptest.NewRequest(http.MethodPost, "/admin/api/fonts/upload", strings.NewReader(""))
	for _, ck := range adminCookies {
		noCSRFUpload.AddCookie(ck)
	}
	noCSRFRec := httptest.NewRecorder()
	srv.ServeHTTP(noCSRFRec, noCSRFUpload)
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without %s on upload, got %d", AdminCSRFHeader, noCSRFRec.Code)
	}

	noCSRFDel := httptest.NewRequest(http.MethodDelete, "/admin/api/fonts/custom?name=test.ttf", nil)
	for _, ck := range adminCookies {
		noCSRFDel.AddCookie(ck)
	}
	noCSRFDelRec := httptest.NewRecorder()
	srv.ServeHTTP(noCSRFDelRec, noCSRFDel)
	if noCSRFDelRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without %s on delete, got %d", AdminCSRFHeader, noCSRFDelRec.Code)
	}

	doAdminReq := func(method, path string, body io.Reader, contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, body)
		for _, ck := range adminCookies {
			req.AddCookie(ck)
		}
		if method != http.MethodGet && method != http.MethodHead {
			req.Header.Set(AdminCSRFHeader, "1")
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 2. GET /admin/api/fonts initial state
	get1 := doAdminReq(http.MethodGet, "/admin/api/fonts", nil, "")
	if get1.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/fonts failed: %d %s", get1.Code, get1.Body.String())
	}
	if get1.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", get1.Header().Get("Cache-Control"))
	}
	var fontsResp1 struct {
		OK                      bool                          `json:"ok"`
		FontsDir                string                        `json:"fontsDir"`
		FontFallback            string                        `json:"fontFallback"`
		FontLatinFallback       string                        `json:"fontLatinFallback"`
		FontMonoFallback        string                        `json:"fontMonoFallback"`
		ScrollbarStyle          string                        `json:"scrollbarStyle"`
		FontRevision            int64                         `json:"fontRevision"`
		MaxFileBytes            int64                         `json:"maxFileBytes"`
		Builtin                 []fonts.BuiltinFontStatus     `json:"builtin"`
		ProprietaryRefs         []fonts.ProprietaryFontStatus `json:"proprietaryRefs"`
		CustomFiles             []fonts.CustomFontFile        `json:"customFiles"`
		AvailableFallbacks      []string                      `json:"availableFallbacks"`
		AvailableLatinFallbacks []string                      `json:"availableLatinFallbacks"`
		AvailableMonoFallbacks  []string                      `json:"availableMonoFallbacks"`
	}
	if err := json.Unmarshal(get1.Body.Bytes(), &fontsResp1); err != nil {
		t.Fatalf("unmarshal fontsResp1: %v", err)
	}
	if !fontsResp1.OK || fontsResp1.FontsDir != fontsDir || fontsResp1.FontFallback != "HarmonyOS Sans SC" || fontsResp1.FontLatinFallback != "" || fontsResp1.FontMonoFallback != "" || fontsResp1.ScrollbarStyle != "overlay" || fontsResp1.MaxFileBytes != 128<<20 {
		t.Fatalf("unexpected initial GET /admin/api/fonts: %+v", fontsResp1)
	}
	if len(fontsResp1.AvailableLatinFallbacks) < 2 || fontsResp1.AvailableLatinFallbacks[0] != "Inter" {
		t.Fatalf("expected Inter baseline in availableLatinFallbacks, got %v", fontsResp1.AvailableLatinFallbacks)
	}
	if len(fontsResp1.AvailableMonoFallbacks) < 3 || fontsResp1.AvailableMonoFallbacks[0] != "JetBrains Mono" {
		t.Fatalf("expected JetBrains Mono baseline in availableMonoFallbacks, got %v", fontsResp1.AvailableMonoFallbacks)
	}
	var checkedPF, checkedSK bool
	for _, pr := range fontsResp1.ProprietaryRefs {
		switch pr.ID {
		case "pingfang-sc":
			checkedPF = len(pr.SourceLinks) == 1 && pr.SourceLinks[0].Kind == "cmd" && strings.Contains(pr.SourceLinks[0].Target, "open -R") && strings.Contains(pr.SourceLinks[0].Target, "PingFang.ttc")
		case "songti-kaiti":
			checkedSK = len(pr.SourceLinks) == 3 &&
				pr.SourceLinks[0].Kind == "path" && pr.SourceLinks[0].Target == "/System/Library/Fonts/Supplemental/" &&
				pr.SourceLinks[1].Kind == "cmd" && strings.Contains(pr.SourceLinks[1].Target, "Kaiti.ttc") &&
				pr.SourceLinks[2].Kind == "path" && pr.SourceLinks[2].OS == "windows"
		}
	}
	if !checkedPF || !checkedSK {
		t.Fatalf("expected updated pingfang-sc (%v) and songti-kaiti (%v) sourceLinks in GET /admin/api/fonts: %+v", checkedPF, checkedSK, fontsResp1.ProprietaryRefs)
	}
	if len(fontsResp1.Builtin) != 6 || len(fontsResp1.ProprietaryRefs) != 8 || len(fontsResp1.CustomFiles) != 0 {
		t.Fatalf("unexpected catalog counts: builtin=%d prop=%d custom=%d", len(fontsResp1.Builtin), len(fontsResp1.ProprietaryRefs), len(fontsResp1.CustomFiles))
	}
	var harmonyReady bool
	for _, b := range fontsResp1.Builtin {
		if b.ID == "harmonyos-sans-sc" && b.Installed {
			harmonyReady = true
		}
	}
	if !harmonyReady {
		t.Fatalf("expected harmonyos-sans-sc installed=true when seeded in builtin/: %+v", fontsResp1.Builtin)
	}

	// 3. Upload valid PingFang.otf & msyh.ttc via streaming multipart
	pingFangOTF := buildTestSFNT("OTTO", []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, text: "PingFang SC", utf16BE: true},
		{platformID: 3, encodingID: 1, languageID: 0x0804, nameID: 1, text: "苹方-简", utf16BE: true},
	})
	bodyStream1, ct1 := buildMultipartStream("file", "PingFang.otf", bytes.NewReader(pingFangOTF))
	up1 := doAdminReq(http.MethodPost, "/admin/api/fonts/upload", bodyStream1, ct1)
	if up1.Code != http.StatusOK {
		t.Fatalf("upload PingFang.otf failed: %d %s", up1.Code, up1.Body.String())
	}
	if up1.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on upload, got %q", up1.Header().Get("Cache-Control"))
	}
	fiPF, err := os.Stat(filepath.Join(fontsDir, "custom", "PingFang.otf"))
	if err != nil {
		t.Fatalf("stat PingFang.otf: %v", err)
	}
	if perm := fiPF.Mode().Perm(); perm != 0o644 {
		t.Fatalf("expected 0644 on uploaded PingFang.otf, got %04o", perm)
	}

	yaheiSimSunTTC := buildTestTTC([][]syntheticNameRec{
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, text: "Microsoft YaHei", utf16BE: true},
			{platformID: 3, encodingID: 1, languageID: 0x0804, nameID: 1, text: "微软雅黑", utf16BE: true},
		},
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, text: "SimSun", utf16BE: true},
			{platformID: 3, encodingID: 1, languageID: 0x0804, nameID: 1, text: "宋体", utf16BE: true},
		},
	})
	bodyStream2, ct2 := buildMultipartStream("file", "msyh.ttc", bytes.NewReader(yaheiSimSunTTC))
	up2 := doAdminReq(http.MethodPost, "/admin/api/fonts/upload", bodyStream2, ct2)
	if up2.Code != http.StatusOK {
		t.Fatalf("upload msyh.ttc failed: %d %s", up2.Code, up2.Body.String())
	}

	kaitiTTC := buildTestTTC([][]syntheticNameRec{
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, text: "Kaiti SC", utf16BE: true},
			{platformID: 3, encodingID: 1, languageID: 0x0804, nameID: 1, text: "楷体-简", utf16BE: true},
		},
		{
			{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, text: "Kaiti TC", utf16BE: true},
		},
	})
	bodyStream3, ct3 := buildMultipartStream("file", "Kaiti.ttc", bytes.NewReader(kaitiTTC))
	up3 := doAdminReq(http.MethodPost, "/admin/api/fonts/upload", bodyStream3, ct3)
	if up3.Code != http.StatusOK {
		t.Fatalf("upload Kaiti.ttc failed: %d %s", up3.Code, up3.Body.String())
	}

	// Verify GET /admin/api/fonts reflects proprietary matches (including Kaiti SC -> songti-kaiti), customFiles, availableFallbacks, and fontRevision=3
	get2 := doAdminReq(http.MethodGet, "/admin/api/fonts", nil, "")
	var fontsResp2 struct {
		FontRevision       int64                         `json:"fontRevision"`
		ProprietaryRefs    []fonts.ProprietaryFontStatus `json:"proprietaryRefs"`
		CustomFiles        []fonts.CustomFontFile        `json:"customFiles"`
		AvailableFallbacks []string                      `json:"availableFallbacks"`
	}
	if err := json.Unmarshal(get2.Body.Bytes(), &fontsResp2); err != nil {
		t.Fatalf("unmarshal fontsResp2: %v", err)
	}
	if fontsResp2.FontRevision != 3 || len(fontsResp2.CustomFiles) != 3 {
		t.Fatalf("expected fontRevision=3 and 3 customFiles, got rev=%d files=%d", fontsResp2.FontRevision, len(fontsResp2.CustomFiles))
	}
	propUploaded := make(map[string]bool)
	for _, pr := range fontsResp2.ProprietaryRefs {
		if pr.Uploaded {
			propUploaded[pr.ID] = true
		}
	}
	for _, wantProp := range []string{"pingfang-sc", "microsoft-yahei", "simsun-simhei", "songti-kaiti"} {
		if !propUploaded[wantProp] {
			t.Fatalf("expected proprietaryRef %q uploaded=true, got %+v", wantProp, fontsResp2.ProprietaryRefs)
		}
	}
	availSet := make(map[string]bool)
	for _, fb := range fontsResp2.AvailableFallbacks {
		availSet[fb] = true
	}
	for _, wantFB := range []string{"HarmonyOS Sans SC", "PingFang SC", "Microsoft YaHei", "SimSun", "Kaiti SC", "Kaiti TC"} {
		if !availSet[wantFB] {
			t.Fatalf("expected %q in availableFallbacks, got %v", wantFB, fontsResp2.AvailableFallbacks)
		}
	}

	// 4. Reject invalid uploads (invalid magic, unsupported ext, dotfile, empty, >128 MiB streaming)
	for _, tc := range []struct {
		name string
		file string
		data []byte
	}{
		{"bad-magic", "notfont.ttf", []byte("<!doctype html><html>not a font</html>")},
		{"bad-ext", "webfont.woff2", pingFangOTF},
		{"dotfile", ".hidden.ttf", pingFangOTF},
		{"empty", "empty.ttf", nil},
	} {
		bs, ct := buildMultipartStream("file", tc.file, bytes.NewReader(tc.data))
		rec := doAdminReq(http.MethodPost, "/admin/api/fonts/upload", bs, ct)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("case %s (%s): expected 400, got %d %s", tc.name, tc.file, rec.Code, rec.Body.String())
		}
	}

	// Oversized streaming upload (128 MiB + 4096 B) -> 413 Request Entity Too Large without buffering in RAM
	oversizeStream, oversizeCT := buildMultipartStream("file", "huge.ttf", &zeroFillReader{
		prefix: pingFangOTF,
		total:  fonts.MaxFontFileBytes + 4096,
	})
	oversizeRec := doAdminReq(http.MethodPost, "/admin/api/fonts/upload", oversizeStream, oversizeCT)
	if oversizeRec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(oversizeRec.Body.String(), "128 MB") {
		t.Fatalf("expected 413 (128 MB limit) on >128 MiB upload, got %d %s", oversizeRec.Code, oversizeRec.Body.String())
	}

	// Confirm zero leftover .upload-*.tmp files in custom/
	customEntries, err := os.ReadDir(filepath.Join(fontsDir, "custom"))
	if err != nil {
		t.Fatalf("readdir custom: %v", err)
	}
	for _, e := range customEntries {
		if strings.HasPrefix(e.Name(), ".") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in custom/: %s", e.Name())
		}
	}

	// 5. PUT /admin/api/settings updates fontFallback="PingFang SC" and scrollbarStyle="classic"
	getSettingsBefore := doAdminReq(http.MethodGet, "/admin/api/settings", nil, "")
	if getSettingsBefore.Code != http.StatusOK || !strings.Contains(getSettingsBefore.Body.String(), `"fontsDir"`) {
		t.Fatalf("expected readonlyEnv.fontsDir in GET /admin/api/settings: %d %s", getSettingsBefore.Code, getSettingsBefore.Body.String())
	}
	var curSettingsWrap struct {
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(getSettingsBefore.Body.Bytes(), &curSettingsWrap); err != nil {
		t.Fatalf("decode GET /admin/api/settings: %v", err)
	}
	curSettingsWrap.Settings["fontFallback"] = "PingFang SC"
	curSettingsWrap.Settings["scrollbarStyle"] = "classic"
	putSettingsBytes, _ := json.Marshal(curSettingsWrap.Settings)
	putRec := doAdminReq(http.MethodPut, "/admin/api/settings", bytes.NewReader(putSettingsBytes), "application/json")
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings failed: %d %s", putRec.Code, putRec.Body.String())
	}
	var putResp struct {
		OK                    bool                  `json:"ok"`
		ScrollbarStyleChanged bool                  `json:"scrollbarStyleChanged"`
		FontFallbackChanged   bool                  `json:"fontFallbackChanged"`
		Settings              store.RuntimeSettings `json:"settings"`
	}
	if err := json.Unmarshal(putRec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("unmarshal putResp: %v", err)
	}
	if !putResp.OK || !putResp.ScrollbarStyleChanged || !putResp.FontFallbackChanged {
		t.Fatalf("expected change flags true, got %+v", putResp)
	}
	if putResp.Settings.FontFallback != "PingFang SC" || putResp.Settings.ScrollbarStyle != "classic" {
		t.Fatalf("unexpected saved settings: %+v", putResp.Settings)
	}

	// Invalid scrollbarStyle value must be rejected with 400 Bad Request
	curSettingsWrap.Settings["scrollbarStyle"] = "neon"
	badSbBytes, _ := json.Marshal(curSettingsWrap.Settings)
	badSbRec := doAdminReq(http.MethodPut, "/admin/api/settings", bytes.NewReader(badSbBytes), "application/json")
	if badSbRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid scrollbarStyle, got %d %s", badSbRec.Code, badSbRec.Body.String())
	}

	// 6. DELETE /admin/api/fonts/custom: path traversal blocked (400), missing (404), deleting active fallback auto-resets to HarmonyOS Sans SC
	travRec := doAdminReq(http.MethodDelete, "/admin/api/fonts/custom?name=../builtin/HarmonyOS_Sans_SC_Regular.ttf", nil, "")
	if travRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on path traversal delete, got %d %s", travRec.Code, travRec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(fontsDir, "builtin", "HarmonyOS_Sans_SC_Regular.ttf")); err != nil {
		t.Fatalf("builtin font must remain untouched: %v", err)
	}

	missDelRec := doAdminReq(http.MethodDelete, "/admin/api/fonts/custom?name=nonexistent.ttf", nil, "")
	if missDelRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing custom font, got %d", missDelRec.Code)
	}

	delPFRec := doAdminReq(http.MethodDelete, "/admin/api/fonts/custom?name=PingFang.otf", nil, "")
	if delPFRec.Code != http.StatusOK {
		t.Fatalf("delete PingFang.otf failed: %d %s", delPFRec.Code, delPFRec.Body.String())
	}
	var delPFResp struct {
		OK            bool                  `json:"ok"`
		Deleted       string                `json:"deleted"`
		FallbackReset bool                  `json:"fallbackReset"`
		Settings      store.RuntimeSettings `json:"settings"`
	}
	if err := json.Unmarshal(delPFRec.Body.Bytes(), &delPFResp); err != nil {
		t.Fatalf("unmarshal delPFResp: %v", err)
	}
	if !delPFResp.OK || !delPFResp.FallbackReset || delPFResp.Settings.FontFallback != "HarmonyOS Sans SC" {
		t.Fatalf("expected deleting active custom font to reset fontFallback to HarmonyOS Sans SC, got %+v", delPFResp)
	}

	delYaheiRec := doAdminReq(http.MethodDelete, "/admin/api/fonts/custom", strings.NewReader(`{"filename":"msyh.ttc"}`), "application/json")
	if delYaheiRec.Code != http.StatusOK {
		t.Fatalf("delete msyh.ttc via JSON body failed: %d %s", delYaheiRec.Code, delYaheiRec.Body.String())
	}
	delKaitiRec := doAdminReq(http.MethodDelete, "/admin/api/fonts/custom?name=Kaiti.ttc", nil, "")
	if delKaitiRec.Code != http.StatusOK {
		t.Fatalf("delete Kaiti.ttc failed: %d %s", delKaitiRec.Code, delKaitiRec.Body.String())
	}

	// 6b. Upload custom Latin font (SF-Pro.ttf), select as fontLatinFallback, verify classification & auto-reset on delete
	sfProTTF := buildTestSFNT("\x00\x01\x00\x00", []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, text: "SF Pro", utf16BE: true},
	})
	sfStream, sfCT := buildMultipartStream("file", "SF-Pro.ttf", bytes.NewReader(sfProTTF))
	sfUpRec := doAdminReq(http.MethodPost, "/admin/api/fonts/upload", sfStream, sfCT)
	if sfUpRec.Code != http.StatusOK {
		t.Fatalf("upload SF-Pro.ttf failed: %d %s", sfUpRec.Code, sfUpRec.Body.String())
	}
	getAfterSF := doAdminReq(http.MethodGet, "/admin/api/fonts", nil, "")
	var fontsAfterSF struct {
		AvailableFallbacks      []string `json:"availableFallbacks"`
		AvailableLatinFallbacks []string `json:"availableLatinFallbacks"`
	}
	if err := json.Unmarshal(getAfterSF.Body.Bytes(), &fontsAfterSF); err != nil {
		t.Fatalf("unmarshal fontsAfterSF: %v", err)
	}
	foundSFInLatin := false
	for _, f := range fontsAfterSF.AvailableLatinFallbacks {
		if f == "SF Pro" {
			foundSFInLatin = true
		}
	}
	if !foundSFInLatin {
		t.Fatalf("expected SF Pro in availableLatinFallbacks, got %v", fontsAfterSF.AvailableLatinFallbacks)
	}
	for _, f := range fontsAfterSF.AvailableFallbacks {
		if f == "SF Pro" {
			t.Fatalf("pure-Latin SF Pro must not appear in CJK availableFallbacks: %v", fontsAfterSF.AvailableFallbacks)
		}
	}

	// PUT /admin/api/settings updates fontLatinFallback="SF Pro"
	curSettingsRec2 := doAdminReq(http.MethodGet, "/admin/api/settings", nil, "")
	var curSettingsWrap2 struct {
		Settings map[string]any `json:"settings"`
	}
	_ = json.Unmarshal(curSettingsRec2.Body.Bytes(), &curSettingsWrap2)
	curSettingsWrap2.Settings["fontLatinFallback"] = "SF Pro"
	putLatinBytes, _ := json.Marshal(curSettingsWrap2.Settings)
	putLatinRec := doAdminReq(http.MethodPut, "/admin/api/settings", bytes.NewReader(putLatinBytes), "application/json")
	if putLatinRec.Code != http.StatusOK {
		t.Fatalf("PUT fontLatinFallback=SF Pro failed: %d %s", putLatinRec.Code, putLatinRec.Body.String())
	}
	var putLatinResp struct {
		OK                       bool                  `json:"ok"`
		FontFallbackChanged      bool                  `json:"fontFallbackChanged"`
		FontLatinFallbackChanged bool                  `json:"fontLatinFallbackChanged"`
		Settings                 store.RuntimeSettings `json:"settings"`
	}
	if err := json.Unmarshal(putLatinRec.Body.Bytes(), &putLatinResp); err != nil {
		t.Fatalf("unmarshal putLatinResp: %v", err)
	}
	if !putLatinResp.OK || !putLatinResp.FontFallbackChanged || !putLatinResp.FontLatinFallbackChanged || putLatinResp.Settings.FontLatinFallback != "SF Pro" {
		t.Fatalf("unexpected putLatinResp: %+v", putLatinResp)
	}

	// Deleting SF-Pro.ttf auto-resets fontLatinFallback back to "" (follow CJK)
	delSFRec := doAdminReq(http.MethodDelete, "/admin/api/fonts/custom?name=SF-Pro.ttf", nil, "")
	if delSFRec.Code != http.StatusOK {
		t.Fatalf("delete SF-Pro.ttf failed: %d %s", delSFRec.Code, delSFRec.Body.String())
	}
	var delSFResp struct {
		OK                 bool                  `json:"ok"`
		FallbackReset      bool                  `json:"fallbackReset"`
		LatinFallbackReset bool                  `json:"latinFallbackReset"`
		Settings           store.RuntimeSettings `json:"settings"`
	}
	if err := json.Unmarshal(delSFRec.Body.Bytes(), &delSFResp); err != nil {
		t.Fatalf("unmarshal delSFResp: %v", err)
	}
	if !delSFResp.OK || delSFResp.FallbackReset || !delSFResp.LatinFallbackReset || delSFResp.Settings.FontLatinFallback != "" {
		t.Fatalf("expected deleting active SF-Pro.ttf to reset fontLatinFallback to empty, got %+v", delSFResp)
	}

	// 6c. Upload custom monospace font (SF-Mono.otf), select as fontMonoFallback, verify classification & auto-reset on delete
	sfMonoOTF := buildTestSFNT("OTTO", []syntheticNameRec{
		{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 16, text: "SF Mono", utf16BE: true},
	})
	sfMonoStream, sfMonoCT := buildMultipartStream("file", "SF-Mono.otf", bytes.NewReader(sfMonoOTF))
	sfMonoUpRec := doAdminReq(http.MethodPost, "/admin/api/fonts/upload", sfMonoStream, sfMonoCT)
	if sfMonoUpRec.Code != http.StatusOK {
		t.Fatalf("upload SF-Mono.otf failed: %d %s", sfMonoUpRec.Code, sfMonoUpRec.Body.String())
	}
	getAfterSFMono := doAdminReq(http.MethodGet, "/admin/api/fonts", nil, "")
	var fontsAfterSFMono struct {
		AvailableFallbacks      []string `json:"availableFallbacks"`
		AvailableLatinFallbacks []string `json:"availableLatinFallbacks"`
		AvailableMonoFallbacks  []string `json:"availableMonoFallbacks"`
	}
	if err := json.Unmarshal(getAfterSFMono.Body.Bytes(), &fontsAfterSFMono); err != nil {
		t.Fatalf("unmarshal fontsAfterSFMono: %v", err)
	}
	foundSFInMono := false
	for _, f := range fontsAfterSFMono.AvailableMonoFallbacks {
		if f == "SF Mono" {
			foundSFInMono = true
		}
	}
	if !foundSFInMono {
		t.Fatalf("expected SF Mono in availableMonoFallbacks, got %v", fontsAfterSFMono.AvailableMonoFallbacks)
	}
	for _, f := range append(append([]string{}, fontsAfterSFMono.AvailableFallbacks...), fontsAfterSFMono.AvailableLatinFallbacks...) {
		if f == "SF Mono" {
			t.Fatalf("monospace SF Mono must not appear in CJK or Latin sans lists")
		}
	}

	curSettingsRec3 := doAdminReq(http.MethodGet, "/admin/api/settings", nil, "")
	var curSettingsWrap3 struct {
		Settings map[string]any `json:"settings"`
	}
	_ = json.Unmarshal(curSettingsRec3.Body.Bytes(), &curSettingsWrap3)
	curSettingsWrap3.Settings["fontMonoFallback"] = "SF Mono"
	putMonoBytes, _ := json.Marshal(curSettingsWrap3.Settings)
	putMonoRec := doAdminReq(http.MethodPut, "/admin/api/settings", bytes.NewReader(putMonoBytes), "application/json")
	if putMonoRec.Code != http.StatusOK {
		t.Fatalf("PUT fontMonoFallback=SF Mono failed: %d %s", putMonoRec.Code, putMonoRec.Body.String())
	}
	var putMonoResp struct {
		OK                      bool                  `json:"ok"`
		FontFallbackChanged     bool                  `json:"fontFallbackChanged"`
		FontMonoFallbackChanged bool                  `json:"fontMonoFallbackChanged"`
		Settings                store.RuntimeSettings `json:"settings"`
	}
	if err := json.Unmarshal(putMonoRec.Body.Bytes(), &putMonoResp); err != nil {
		t.Fatalf("unmarshal putMonoResp: %v", err)
	}
	if !putMonoResp.OK || !putMonoResp.FontFallbackChanged || !putMonoResp.FontMonoFallbackChanged || putMonoResp.Settings.FontMonoFallback != "SF Mono" {
		t.Fatalf("unexpected putMonoResp: %+v", putMonoResp)
	}

	delSFMonoRec := doAdminReq(http.MethodDelete, "/admin/api/fonts/custom?name=SF-Mono.otf", nil, "")
	if delSFMonoRec.Code != http.StatusOK {
		t.Fatalf("delete SF-Mono.otf failed: %d %s", delSFMonoRec.Code, delSFMonoRec.Body.String())
	}
	var delSFMonoResp struct {
		OK                bool                  `json:"ok"`
		FallbackReset     bool                  `json:"fallbackReset"`
		MonoFallbackReset bool                  `json:"monoFallbackReset"`
		Settings          store.RuntimeSettings `json:"settings"`
	}
	if err := json.Unmarshal(delSFMonoRec.Body.Bytes(), &delSFMonoResp); err != nil {
		t.Fatalf("unmarshal delSFMonoResp: %v", err)
	}
	if !delSFMonoResp.OK || delSFMonoResp.FallbackReset || !delSFMonoResp.MonoFallbackReset || delSFMonoResp.Settings.FontMonoFallback != "" {
		t.Fatalf("expected deleting active SF-Mono.otf to reset fontMonoFallback to empty, got %+v", delSFMonoResp)
	}

	// Verify audit trail captured font_uploaded and font_deleted
	audits := st.ListAudit(store.AuditCategoryAll, 50)
	var sawUploaded, sawDeleted bool
	for _, a := range audits {
		if a.Action == "font_uploaded" {
			sawUploaded = true
		}
		if a.Action == "font_deleted" {
			sawDeleted = true
		}
	}
	if !sawUploaded || !sawDeleted {
		t.Fatalf("expected font_uploaded (%v) and font_deleted (%v) in audit trail", sawUploaded, sawDeleted)
	}

	// 7. Per-API-Key scrollbarStyle override via /admin/api/keys/{id}/policy
	createKeyRec := doAdminReq(http.MethodPost, "/admin/api/keys", strings.NewReader(`{"name":"Panel App","namespace":"panel-ns","scopes":["browser:read","browser:launch"]}`), "application/json")
	if createKeyRec.Code != http.StatusOK && createKeyRec.Code != http.StatusCreated {
		t.Fatalf("create key failed: %d %s", createKeyRec.Code, createKeyRec.Body.String())
	}
	var createKeyResp struct {
		Item struct {
			ID string `json:"id"`
		} `json:"item"`
	}
	if err := json.Unmarshal(createKeyRec.Body.Bytes(), &createKeyResp); err != nil || createKeyResp.Item.ID == "" {
		t.Fatalf("decode createKeyResp: %v %s", err, createKeyRec.Body.String())
	}
	keyID := createKeyResp.Item.ID

	// Global is currently "classic"; override panel-ns to "overlay"
	putPolRec := doAdminReq(http.MethodPut, "/admin/api/keys/"+keyID+"/policy", strings.NewReader(`{"scrollbarStyle":"overlay"}`), "application/json")
	if putPolRec.Code != http.StatusOK {
		t.Fatalf("PUT key policy failed: %d %s", putPolRec.Code, putPolRec.Body.String())
	}
	var putPolResp struct {
		OK                    bool                     `json:"ok"`
		ScrollbarStyleChanged bool                     `json:"scrollbarStyleChanged"`
		Effective             store.EffectiveAppPolicy `json:"effective"`
		PolicySummary         []string                 `json:"policySummary"`
	}
	if err := json.Unmarshal(putPolRec.Body.Bytes(), &putPolResp); err != nil {
		t.Fatalf("unmarshal putPolResp: %v", err)
	}
	if !putPolResp.OK || !putPolResp.ScrollbarStyleChanged || putPolResp.Effective.ScrollbarStyle != "overlay" {
		t.Fatalf("unexpected key policy response: %+v", putPolResp)
	}
	if st.ResolveEffectivePolicy("panel-ns").ScrollbarStyle != "overlay" || st.ResolveEffectivePolicy("other-ns").ScrollbarStyle != "classic" {
		t.Fatalf("namespace isolation broken: panel-ns=%q other-ns=%q", st.ResolveEffectivePolicy("panel-ns").ScrollbarStyle, st.ResolveEffectivePolicy("other-ns").ScrollbarStyle)
	}

	listKeysRec := doAdminReq(http.MethodGet, "/admin/api/keys", nil, "")
	if !strings.Contains(listKeysRec.Body.String(), "滚动条:悬浮") {
		t.Fatalf("expected policySummary badge 滚动条:悬浮 in GET /admin/api/keys: %s", listKeysRec.Body.String())
	}

	// 8. Stateless store rejects font upload and delete with 409 Conflict
	statelessSrv, _, _, statelessCookies, _ := newFontsTestServer(t, true)
	slStream, slCT := buildMultipartStream("file", "PingFang.otf", bytes.NewReader(pingFangOTF))
	slUpReq := httptest.NewRequest(http.MethodPost, "/admin/api/fonts/upload", slStream)
	slUpReq.Header.Set("Content-Type", slCT)
	slUpReq.Header.Set(AdminCSRFHeader, "1")
	for _, ck := range statelessCookies {
		slUpReq.AddCookie(ck)
	}
	slUpRec := httptest.NewRecorder()
	statelessSrv.ServeHTTP(slUpRec, slUpReq)
	if slUpRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on stateless upload, got %d %s", slUpRec.Code, slUpRec.Body.String())
	}
}

func TestAdminFontsFrontendSubtabKeysDrawerAndStitchMetadataContract(t *testing.T) {
	settingsJS, err := os.ReadFile(filepath.Join("..", "web", "admin", "views", "settings.js"))
	if err != nil {
		t.Fatalf("read settings.js: %v", err)
	}
	sStr := string(settingsJS)
	// Sub-tab order: basic -> extensions -> fonts -> stream -> security
	idxBasic := strings.Index(sStr, `data-stab="basic"`)
	idxExt := strings.Index(sStr, `data-stab="extensions"`)
	idxFonts := strings.Index(sStr, `data-stab="fonts"`)
	idxStream := strings.Index(sStr, `data-stab="stream"`)
	idxSec := strings.Index(sStr, `data-stab="security"`)
	if !(idxBasic >= 0 && idxBasic < idxExt && idxExt < idxFonts && idxFonts < idxStream && idxStream < idxSec) {
		t.Fatalf("unexpected settings sub-tab order: basic=%d ext=%d fonts=%d stream=%d sec=%d", idxBasic, idxExt, idxFonts, idxStream, idxSec)
	}
	for _, token := range []string{
		`id="st-scrollbar-style-seg"`,
		`data-scrollbar="overlay"`,
		`data-scrollbar="classic"`,
		`data-spanel="fonts"`,
		`id="st-font-match-card"`,
		`id="st-font-fallback"`,
		`id="st-font-latin-fallback"`,
		`fontLatinFallback`,
		`st.fontLatinFallbackName`,
		`st.fontLatinOptFollowCjk`,
		`id="st-font-mono-fallback"`,
		`fontMonoFallback`,
		`st.fontMonoFallbackName`,
		`st.fontMonoOptAuto`,
		`id="st-font-builtin-card"`,
		`id="st-font-builtin-list"`,
		`id="st-font-custom-card"`,
		`id="st-font-custom-list"`,
		`id="st-font-dropzone"`,
		`id="st-font-file-input"`,
		`id="st-font-ref-tbody"`,
	} {
		if !strings.Contains(sStr, token) {
			t.Fatalf("settings.js missing required token %s", token)
		}
	}

	keysJS, err := os.ReadFile(filepath.Join("..", "web", "admin", "views", "keys.js"))
	if err != nil {
		t.Fatalf("read keys.js: %v", err)
	}
	kStr := string(keysJS)
	for _, token := range []string{
		`id="kp-block-scrollbar"`,
		`data-mode-toggle="customScrollbar"`,
		`id="kp-inh-scrollbar"`,
		`id="kp-scrollbar-seg"`,
		`payload.scrollbarStyle`,
	} {
		if !strings.Contains(kStr, token) {
			t.Fatalf("keys.js missing required scrollbar override token %s", token)
		}
	}

	stitchMeta, err := os.ReadFile(filepath.Join("..", "..", ".stitch", "metadata.json"))
	if err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("read .stitch/metadata.json: %v", err)
		}
	} else if !strings.Contains(string(stitchMeta), `"settings-fonts-v2"`) || !strings.Contains(string(stitchMeta), `"39c4ea9b8a234e799f9f02fabcb2e341"`) {
		t.Fatalf(".stitch/metadata.json missing settings-fonts-v2 screen registration")
	}

	// Verify subtab persistence tokens, clickable font source links (zero file://), and .subtabs vertical scrollbar fix
	for _, wantSettingsTok := range []string{
		`MAX_FONT_FILE_BYTES = 128 * 1024 * 1024`,
		`SETTINGS_SUBTAB_STORAGE_KEY = 'ange_chrome_admin_settings_subtab'`,
		`applyActiveSubTab`,
		`syncRouteParam`,
		`font-source-list`,
		`font-source-link is-external`,
		`font-source-link is-path`,
		`font-source-link is-cmd`,
		`btn.dataset.copyPath`,
		`btn.dataset.copyCmd`,
		`btn.dataset.pathOs`,
		`/System/Library/Fonts/Supplemental/`,
		`Songti.ttc / Kaiti.ttc / simkai.ttf`,
		`open -R "$(find /System/Library/AssetsV2 /System/Library/Fonts -name PingFang.ttc`,
		`open -R "$(find /System/Library/AssetsV2 /System/Library/Fonts -name Kaiti.ttc`,
	} {
		if !strings.Contains(sStr, wantSettingsTok) {
			t.Fatalf("settings.js missing required subtab/font-source token %q", wantSettingsTok)
		}
	}
	if strings.Contains(strings.ToLower(sStr), "file:///") {
		t.Fatal("settings.js must never emit browser-blocked file:/// links")
	}

	adminCSS, err := os.ReadFile(filepath.Join("..", "web", "admin", "admin.css"))
	if err != nil {
		t.Fatalf("read admin.css: %v", err)
	}
	cssStr := string(adminCSS)
	for _, wantCSSTok := range []string{
		`overflow-y: hidden;`,
		`scrollbar-width: none;`,
		`padding-bottom: 1px;`,
		`.subtabs::-webkit-scrollbar`,
		`.font-source-list`,
		`.font-source-link`,
		`.font-source-link.is-cmd`,
	} {
		if !strings.Contains(cssStr, wantCSSTok) {
			t.Fatalf("admin.css missing subtabs/font-source style token %q", wantCSSTok)
		}
	}
}

func TestFontBatchRejectsInvalidPartBeforeCommit(t *testing.T) {
	s, _, _, _, _ := newFontsTestServer(t, false)
	before := s.store.GetSettings().FontRevision
	good := buildTestSFNT("OTTO", []syntheticNameRec{{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, text: "Batch Sans", utf16BE: true}})
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for _, file := range []struct {
		name string
		data []byte
	}{{"good.otf", good}, {"empty.otf", nil}} {
		part, err := writer.CreateFormFile("file", file.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(file.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/admin/api/fonts/upload", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	s.handleAdminFontsUpload(w, req)
	if w.Code != 400 {
		t.Fatalf("unexpected response %d %s", w.Code, w.Body.String())
	}
	_, err := os.Stat(filepath.Join(s.cfg.FontsDir, "custom", "good.otf"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err == nil || before != s.store.GetSettings().FontRevision {
		t.Errorf("failed batch changed disk or font revision: %v", s.store.GetSettings().FontRevision)
	}
}

func TestFontDeleteRestoresFileOnRevisionFailure(t *testing.T) {
	s, st, dir, _, _ := newFontsTestServer(t, false)
	font := buildTestSFNT("OTTO", []syntheticNameRec{{platformID: 3, encodingID: 1, languageID: 0x0409, nameID: 1, text: "SF Pro", utf16BE: true}})
	if _, err := fonts.SaveCustomFont(dir, "current.otf", bytes.NewReader(font), fonts.MaxFontFileBytes); err != nil {
		t.Fatal(err)
	}
	before, err := st.UpdateSettings(st.GetSettings().WithFontLatinFallback("SF Pro"), "")
	if err != nil {
		t.Fatal(err)
	}
	// Make only the final state rename fail. The shared fonts directory remains writable.
	state := filepath.Join(s.cfg.DataDir, "state.json")
	if err := os.Rename(state, state+".orig"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(state); err != nil {
			t.Error(err)
		}
		if err := os.Rename(state+".orig", state); err != nil {
			t.Error(err)
		}
	})
	req := httptest.NewRequest(http.MethodDelete, "/admin/api/fonts/custom?name=current.otf", nil)
	w := httptest.NewRecorder()
	s.handleAdminFontsCustomDelete(w, req)
	if w.Code != 500 || !strings.Contains(w.Body.String(), "font_revision_update_failed") {
		t.Fatalf("unexpected response %d %s", w.Code, w.Body.String())
	}
	after := st.GetSettings()
	if after.FontRevision != before.FontRevision || after.FontLatinFallback != before.FontLatinFallback {
		t.Errorf("failed deletion changed settings: revision %d, Latin fallback %q", after.FontRevision, after.FontLatinFallback)
	}
	for _, entry := range st.ListAudit(store.AuditCategoryAll, 50) {
		if entry.Action == "font_deleted" {
			t.Error("failed deletion added a success audit")
		}
	}
	got, err := os.ReadFile(filepath.Join(dir, fonts.CustomSubdir, "current.otf"))
	if err != nil || !bytes.Equal(got, font) {
		t.Fatalf("failed deletion lost original font: %v", err)
	}
}

func TestFontUploadRejectsDirectoryAndReportsReplacedFallbacks(t *testing.T) {
	s, st, dir, _, _ := newFontsTestServer(t, false)
	old := buildTestTTC([][]syntheticNameRec{
		{{platformID: 3, encodingID: 1, languageID: 0x409, nameID: 1, text: "PingFang SC", utf16BE: true}},
		{{platformID: 3, encodingID: 1, languageID: 0x409, nameID: 1, text: "SF Pro", utf16BE: true}},
	})
	replacement := buildTestSFNT("OTTO", []syntheticNameRec{{platformID: 3, encodingID: 1, languageID: 0x409, nameID: 1, text: "New CJK", utf16BE: true}})
	upload := func(name string) *httptest.ResponseRecorder {
		body, ct := buildMultipartStream("file", name, bytes.NewReader(replacement))
		req := httptest.NewRequest(http.MethodPost, "/admin/api/fonts/upload", body)
		req.Header.Set("Content-Type", ct)
		w := httptest.NewRecorder()
		s.handleAdminFontsUpload(w, req)
		return w
	}
	if _, err := fonts.SaveCustomFont(dir, "current.ttc", bytes.NewReader(old), fonts.MaxFontFileBytes); err != nil {
		t.Fatal(err)
	}
	t.Run("directory", func(t *testing.T) {
		before := st.GetSettings().FontRevision
		w := upload("subdirectory/current.ttc")
		got, err := os.ReadFile(filepath.Join(dir, fonts.CustomSubdir, "current.ttc"))
		if w.Code != http.StatusBadRequest || st.GetSettings().FontRevision != before || err != nil || !bytes.Equal(got, old) {
			t.Fatalf("directory-prefixed upload returned %d, preserved original %v, error %v", w.Code, bytes.Equal(got, old), err)
		}
	})
	t.Run("replacement", func(t *testing.T) {
		settings := st.GetSettings().WithFontLatinFallback("SF Pro")
		settings.FontFallback = "PingFang SC"
		if _, err := st.UpdateSettings(settings, ""); err != nil {
			t.Fatal(err)
		}
		w := upload("current.ttc")
		var result struct {
			FallbackReset      bool                  `json:"fallbackReset"`
			LatinFallbackReset bool                  `json:"latinFallbackReset"`
			Settings           store.RuntimeSettings `json:"settings"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || !result.FallbackReset || !result.LatinFallbackReset || result.Settings.FontFallback != store.DefaultFontFallback || result.Settings.FontLatinFallback != "" {
			t.Fatalf("replacement returned %d, reset flags %v/%v, fallbacks %q/%q", w.Code, result.FallbackReset, result.LatinFallbackReset, result.Settings.FontFallback, result.Settings.FontLatinFallback)
		}
	})
}
