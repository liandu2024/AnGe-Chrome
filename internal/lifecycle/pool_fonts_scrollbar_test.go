package lifecycle

import (
	"archive/zip"
	"context"
	"encoding/json"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/store"
)

func TestPoolManagerScrollbarFlagsFontMountsAndIdleVsActiveReconcile(t *testing.T) {
	clk := newFakeClock()
	dk := newFakePoolDocker(clk.Now)

	hostRoot := t.TempDir()
	hostFonts := filepath.Join(hostRoot, "shared-fonts")
	policyRoot := filepath.Join(hostRoot, "chrome-policy")
	dk.gatewayMounts = []dockerctl.MountPoint{
		{Type: "bind", Source: filepath.Join(hostRoot, "gateway"), Destination: "/data", RW: true},
		{Type: "bind", Source: hostFonts, Destination: "/fonts", RW: true},
		{Type: "bind", Source: filepath.Join(hostRoot, "init"), Destination: "/init-scripts", RW: false},
		{Type: "bind", Source: policyRoot, Destination: "/chrome-policy", RW: true},
	}

	defSettings := store.DefaultRuntimeSettings()
	defSettings.MaxActiveBrowsers = 4
	st, err := store.Open(store.Options{
		DataDir:         t.TempDir(),
		FlushInterval:   time.Hour,
		Now:             clk.Now,
		DefaultSettings: defSettings,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:           "/data",
		FontsDir:          "/fonts",
		InitScriptsDir:    "/init-scripts",
		ChromePolicyDir:   "/chrome-policy",
		GatewayContainer:  "ange-chrome-gateway",
		Driver:            config.DriverSelkies,
		PoolEnabled:       true,
		PoolNetwork:       "ange-chrome-net",
		MaxActiveBrowsers: 4,
		DefaultUIMode:     config.UIModeStandard,
		CDPProxyPort:      9223,
		AppLauncherPort:   9224,
		StopTimeout:       20 * time.Second,
		WakingTimeout:     5 * time.Second,
		BrowserTemplate:   config.DefaultBrowserTemplateConfig(),
	}

	pool, err := NewPoolManager(PoolOptions{
		Config:        cfg,
		Docker:        dk,
		Store:         st,
		ProbeInterval: 5 * time.Millisecond,
		IdleCheckTick: time.Hour,
		Now:           clk.Now,
		NewDriver: func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error) {
			return &fakePoolDriver{docker: dk, containerName: containerName, upstreamAddr: upstreamAddr, cdpAddr: cdpAddr}, nil
		},
		NewCDP: func(_, _ string, _ bool) cdp.Inspector {
			return &closeTrackingPoolCDP{}
		},
	})
	if err != nil {
		t.Fatalf("NewPoolManager: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()
	if err := pool.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := pool.HostFontsDir(); got != hostFonts {
		t.Fatalf("HostFontsDir = %q, want %q", got, hostFonts)
	}

	// 1. Default overlay scrollbar + HarmonyOS Sans SC fallback + /usr/local/share/fonts/ange:ro mount
	idleID, _ := store.DeriveWorkspaceIdentity("appa", "idle_user")
	activeID, _ := store.DeriveWorkspaceIdentity("appa", "active_user")
	sleepID, _ := store.DeriveWorkspaceIdentity("appb", "sleep_user")

	instIdle, err := pool.EnsureAwake(ctx, idleID, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake(idleID): %v", err)
	}
	instActive, err := pool.EnsureAwake(ctx, activeID, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake(activeID): %v", err)
	}
	instActive.Manager.OnWSOpen()

	instSleep, err := pool.EnsureAwake(ctx, sleepID, store.UIModeStandard, "", "")
	if err != nil {
		t.Fatalf("EnsureAwake(sleepID): %v", err)
	}
	if _, err := instSleep.Manager.SleepNow(ctx); err != nil {
		t.Fatalf("SleepNow(sleepID): %v", err)
	}

	specIdle, ok := dk.containerSpec(idleID.ContainerName)
	if !ok {
		t.Fatal("expected idle container spec")
	}
	if specIdle.Labels[dockerctl.LabelScrollbarStyle] != store.ScrollbarStyleOverlay {
		t.Fatalf("LabelScrollbarStyle = %q, want overlay", specIdle.Labels[dockerctl.LabelScrollbarStyle])
	}
	if specIdle.Labels[dockerctl.LabelFontConfig] != "HarmonyOS Sans SC|0" {
		t.Fatalf("LabelFontConfig = %q, want HarmonyOS Sans SC|0", specIdle.Labels[dockerctl.LabelFontConfig])
	}
	if !sliceContains(specIdle.Binds, hostFonts+":/usr/local/share/fonts/ange:ro") {
		t.Fatalf("Binds missing shared fonts RO mount: %v", specIdle.Binds)
	}
	if !sliceContains(specIdle.Env, "ANGE_FONT_FALLBACK=HarmonyOS Sans SC") || !sliceContains(specIdle.Env, "ANGE_FONT_LATIN_FALLBACK=") || !sliceContains(specIdle.Env, "ANGE_FONT_REV=0") {
		t.Fatalf("Env missing ANGE_FONT_FALLBACK/ANGE_FONT_LATIN_FALLBACK/ANGE_FONT_REV: %v", specIdle.Env)
	}
	foundOverlayFlag := false
	for _, kv := range specIdle.Env {
		if strings.HasPrefix(kv, "CHROME_CLI=") && strings.Contains(kv, "--enable-features=OverlayScrollbar") {
			foundOverlayFlag = true
		}
	}
	if !foundOverlayFlag {
		t.Fatalf("expected --enable-features=OverlayScrollbar in CHROME_CLI: %v", specIdle.Env)
	}

	// Verify ExtraChromeFlags already containing OverlayScrollbar does not duplicate the flag
	cfgDup := *cfg
	cfgDup.BrowserTemplate.ExtraChromeFlags = "--enable-features=OverlayScrollbar,VaapiVideoDecoder"
	poolDup, _ := NewPoolManager(PoolOptions{Config: &cfgDup, Docker: dk, Store: st, Now: clk.Now})
	dupSpec := poolDup.BuildContainerSpec(idleID, store.UIModeStandard)
	for _, kv := range dupSpec.Env {
		if strings.HasPrefix(kv, "CHROME_CLI=") && strings.Count(kv, "OverlayScrollbar") != 1 {
			t.Fatalf("expected exactly 1 OverlayScrollbar occurrence when ExtraChromeFlags already includes it, got %q", kv)
		}
	}
	poolDup.Close()

	// 2. Switch global settings to classic scrollbar + PingFang SC fallback (FontRevision increments 0 -> 1)
	// and override appb per-namespace policy to keep overlay scrollbar.
	rt := st.GetSettings()
	rt.ScrollbarStyle = store.ScrollbarStyleClassic
	rt.FontFallback = "PingFang SC"
	if _, err := st.UpdateSettings(rt, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	overlayOverride := store.ScrollbarStyleOverlay
	if _, _, err := st.UpdateAppPolicy("appb", store.AppPolicy{ScrollbarStyle: &overlayOverride}, "admin", "127.0.0.1"); err != nil {
		t.Fatalf("UpdateAppPolicy(appb): %v", err)
	}

	// ReconcileRuntimeContainersForNamespaces:
	// - idleID (running, ActiveWS=0) -> cleaned up immediately (reconciledIdle=1)
	// - activeID (running, ActiveWS=1) -> untouched so active session isn't interrupted (activeAffected=1)
	// - sleepID (sleeping) -> untouched until next wake
	reconciledIdle, activeAffected := pool.ReconcileRuntimeContainersForNamespaces(ctx)
	if reconciledIdle != 1 || activeAffected != 1 {
		t.Fatalf("ReconcileRuntimeContainersForNamespaces = (idle=%d, active=%d), want (1, 1)", reconciledIdle, activeAffected)
	}
	if instIdle.Manager.State() != StateSleeping {
		t.Fatalf("expected idle workspace stopped to StateSleeping, got %s", instIdle.Manager.State())
	}
	if instActive.Manager.State() != StateReady {
		t.Fatalf("expected active workspace to remain StateReady without interruption, got %s", instActive.Manager.State())
	}

	// Re-waking idleID (appa -> classic scrollbar + PingFang SC|1) must omit OverlayScrollbar flag
	if _, err := pool.EnsureAwake(ctx, idleID, store.UIModeStandard, "", ""); err != nil {
		t.Fatalf("re-wake idleID: %v", err)
	}
	specClassic, _ := dk.containerSpec(idleID.ContainerName)
	if specClassic.Labels[dockerctl.LabelScrollbarStyle] != store.ScrollbarStyleClassic || specClassic.Labels[dockerctl.LabelFontConfig] != "PingFang SC|1" {
		t.Fatalf("unexpected recreated labels on idleID: %v", specClassic.Labels)
	}
	for _, kv := range specClassic.Env {
		if strings.HasPrefix(kv, "CHROME_CLI=") && strings.Contains(kv, "OverlayScrollbar") {
			t.Fatalf("classic scrollbar must NOT inject OverlayScrollbar into CHROME_CLI: %q", kv)
		}
	}

	// Re-waking sleepID (appb -> per-key overlay override + PingFang SC|1) must smoothly recreate & include OverlayScrollbar
	if _, err := pool.EnsureAwake(ctx, sleepID, store.UIModeStandard, "", ""); err != nil {
		t.Fatalf("re-wake sleepID: %v", err)
	}
	specAppB, _ := dk.containerSpec(sleepID.ContainerName)
	if specAppB.Labels[dockerctl.LabelScrollbarStyle] != store.ScrollbarStyleOverlay || specAppB.Labels[dockerctl.LabelFontConfig] != "PingFang SC|1" {
		t.Fatalf("unexpected recreated labels on sleepID: %v", specAppB.Labels)
	}

	// Verify updating FontLatinFallback updates LabelFontConfig and ANGE_FONT_LATIN_FALLBACK env
	rtLatin := st.GetSettings()
	rtLatin.FontLatinFallback = "SF Pro"
	if _, err := st.UpdateSettings(rtLatin, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(FontLatinFallback=SF Pro): %v", err)
	}
	specLatin := pool.BuildContainerSpec(idleID, store.UIModeStandard)
	if specLatin.Labels[dockerctl.LabelFontConfig] != "PingFang SC|SF Pro|2" {
		t.Fatalf("specLatin LabelFontConfig = %q, want PingFang SC|SF Pro|2", specLatin.Labels[dockerctl.LabelFontConfig])
	}
	if !sliceContains(specLatin.Env, "ANGE_FONT_LATIN_FALLBACK=SF Pro") {
		t.Fatalf("specLatin Env missing ANGE_FONT_LATIN_FALLBACK=SF Pro: %v", specLatin.Env)
	}

	// Verify updating FontMonoFallback updates LabelFontConfig and ANGE_FONT_MONO_FALLBACK env
	rtMono := st.GetSettings()
	rtMono.FontMonoFallback = "SF Mono"
	if _, err := st.UpdateSettings(rtMono, "127.0.0.1"); err != nil {
		t.Fatalf("UpdateSettings(FontMonoFallback=SF Mono): %v", err)
	}
	specMono := pool.BuildContainerSpec(idleID, store.UIModeStandard)
	if specMono.Labels[dockerctl.LabelFontConfig] != "PingFang SC|SF Pro|SF Mono|3" {
		t.Fatalf("specMono LabelFontConfig = %q, want PingFang SC|SF Pro|SF Mono|3", specMono.Labels[dockerctl.LabelFontConfig])
	}
	if !sliceContains(specMono.Env, "ANGE_FONT_MONO_FALLBACK=SF Mono") {
		t.Fatalf("specMono Env missing ANGE_FONT_MONO_FALLBACK=SF Mono: %v", specMono.Env)
	}
}

func TestKeepaliveFontconfigAndChromePrefsWithLatinFallback(t *testing.T) {
	scriptBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh"))
	if err != nil {
		t.Fatalf("ReadFile(20-chrome-keepalive.sh): %v", err)
	}
	raw := string(scriptBytes)

	// 1. Verify 99-ange-fonts.conf prepends Inter -> Inter Variable before CJK fallback in both Python3 & POSIX paths
	fcStart := strings.Index(raw, "# BEGIN_ANGE_FONTCONFIG_SH")
	fcEnd := strings.Index(raw, "# END_ANGE_FONTCONFIG_SH")
	if fcStart < 0 || fcEnd <= fcStart {
		t.Fatal("missing fontconfig markers in 20-chrome-keepalive.sh")
	}
	fcSnippet := "set -eu\n" + raw[fcStart:fcEnd+len("# END_ANGE_FONTCONFIG_SH")] + "\n"

	type fcAlias struct {
		Family string   `xml:"family"`
		Prefer []string `xml:"prefer>family"`
	}
	type fcRoot struct {
		XMLName xml.Name  `xml:"fontconfig"`
		Aliases []fcAlias `xml:"alias"`
	}
	verifyLatinChain := func(t *testing.T, label string, xmlBytes []byte, wantPrefix []string) {
		t.Helper()
		var parsed fcRoot
		if err := xml.Unmarshal(xmlBytes, &parsed); err != nil {
			t.Fatalf("[%s] invalid XML: %v\n%s", label, err, string(xmlBytes))
		}
		aliasMap := make(map[string][]string, len(parsed.Aliases))
		for _, a := range parsed.Aliases {
			aliasMap[a.Family] = a.Prefer
		}
		for _, gen := range []string{"sans-serif", "system-ui"} {
			chain := aliasMap[gen]
			if len(chain) < len(wantPrefix) || !reflect.DeepEqual(chain[:len(wantPrefix)], wantPrefix) {
				t.Fatalf("[%s] %s chain = %v, want prefix %v", label, gen, chain, wantPrefix)
			}
			// Ensure no duplicate Inter entries
			seen := make(map[string]int)
			for _, f := range chain {
				seen[strings.ToLower(f)]++
				if seen[strings.ToLower(f)] > 1 {
					t.Fatalf("[%s] duplicate family %q in %s chain: %v", label, f, gen, chain)
				}
			}
		}
	}

	tmpDir := t.TempDir()
	fontsMount := filepath.Join(tmpDir, "ange-fonts")
	if err := os.MkdirAll(fontsMount, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	outPy := filepath.Join(tmpDir, "conf.d", "99-ange-fonts-py.conf")
	cmdPy := exec.Command("bash", "-c", fcSnippet)
	cmdPy.Env = append(os.Environ(),
		"ANGE_FONTS_MOUNT_DIR="+fontsMount,
		"ANGE_FONTCONFIG_OUT="+outPy,
		"ANGE_FONT_FALLBACK=PingFang SC",
		"ANGE_FONT_LATIN_FALLBACK=Inter",
		"ANGE_SKIP_FC_CACHE=1",
	)
	if out, err := cmdPy.CombinedOutput(); err != nil {
		t.Fatalf("python3 fontconfig latin snippet failed: %v\n%s", err, string(out))
	}
	xmlPy, err := os.ReadFile(outPy)
	if err != nil {
		t.Fatalf("ReadFile(outPy): %v", err)
	}
	verifyLatinChain(t, "python3-inter", xmlPy, []string{"Inter", "Inter Variable", "PingFang SC", "HarmonyOS Sans SC"})

	noPyBin := filepath.Join(tmpDir, "no-py-bin")
	if err := os.MkdirAll(noPyBin, 0o755); err != nil {
		t.Fatalf("MkdirAll(noPyBin): %v", err)
	}
	for _, tool := range []string{"dirname", "mkdir", "printf", "tr", "awk", "cut", "sed", "chmod", "mv", "grep", "rm"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			_ = os.Symlink(p, filepath.Join(noPyBin, tool))
		}
	}
	outSh := filepath.Join(tmpDir, "conf.d", "99-ange-fonts-sh.conf")
	cmdSh := exec.Command("bash", "-c", fcSnippet)
	cmdSh.Env = []string{
		"PATH=" + noPyBin,
		"ANGE_FONTS_MOUNT_DIR=" + fontsMount,
		"ANGE_FONTCONFIG_OUT=" + outSh,
		"ANGE_FONT_FALLBACK=PingFang SC",
		"ANGE_FONT_LATIN_FALLBACK=Inter",
		"ANGE_SKIP_FC_CACHE=1",
	}
	if out, err := cmdSh.CombinedOutput(); err != nil {
		t.Fatalf("posix fontconfig latin snippet failed: %v\n%s", err, string(out))
	}
	xmlSh, err := os.ReadFile(outSh)
	if err != nil {
		t.Fatalf("ReadFile(outSh): %v", err)
	}
	verifyLatinChain(t, "posix-inter", xmlSh, []string{"Inter", "Inter Variable", "PingFang SC", "HarmonyOS Sans SC"})

	// 2. Verify Chrome Preferences resolves "Inter" -> "Inter Variable" via fc-list, falls back safely on missing font, and reverts cleanly on empty ""
	cpStart := strings.Index(raw, "# BEGIN_ANGE_CHROME_PREFS_SH")
	cpEnd := strings.Index(raw, "# END_ANGE_CHROME_PREFS_SH")
	if cpStart < 0 || cpEnd <= cpStart {
		t.Fatal("missing chrome prefs markers in 20-chrome-keepalive.sh")
	}
	cpSnippet := "set -eu\n" + raw[cpStart:cpEnd+len("# END_ANGE_CHROME_PREFS_SH")] + "\n"

	toolBin := filepath.Join(tmpDir, "tool-bin")
	if err := os.MkdirAll(toolBin, 0o755); err != nil {
		t.Fatalf("MkdirAll(toolBin): %v", err)
	}
	for _, tool := range []string{"dirname", "mkdir", "chown", "python3"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			if tool == "python3" && strings.Contains(p, ".local/bin") {
				if _, stErr := os.Stat("/usr/bin/python3"); stErr == nil {
					p = "/usr/bin/python3"
				}
			}
			_ = os.Symlink(p, filepath.Join(toolBin, tool))
		}
	}
	fakeFc := filepath.Join(toolBin, "fc-list")
	if err := os.WriteFile(fakeFc, []byte("#!/bin/sh\nprintf 'Inter Variable\\nPingFang SC\\nSongti SC\\n'\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(fake fc-list): %v", err)
	}

	type prefsDoc struct {
		Webkit struct {
			Webprefs struct {
				Fonts map[string]map[string]string `json:"fonts"`
			} `json:"webprefs"`
		} `json:"webkit"`
	}
	prefsFile := filepath.Join(tmpDir, "latin-profile", "Default", "Preferences")

	// Inter -> resolved to installed "Inter Variable"
	cmdCP1 := exec.Command("bash", "-c", cpSnippet)
	cmdCP1.Env = []string{
		"PATH=" + toolBin,
		"ANGE_CHROME_PREFS_FILE=" + prefsFile,
		"ANGE_FONT_FALLBACK=PingFang SC",
		"ANGE_FONT_LATIN_FALLBACK=Inter",
	}
	if out, err := cmdCP1.CombinedOutput(); err != nil {
		t.Fatalf("chrome prefs Inter failed: %v\n%s", err, string(out))
	}
	var doc1 prefsDoc
	b1, _ := os.ReadFile(prefsFile)
	_ = json.Unmarshal(b1, &doc1)
	wantInter := map[string]string{"Zyyy": "Inter Variable", "Hans": "Inter Variable", "Hant": "Inter Variable"}
	if !reflect.DeepEqual(doc1.Webkit.Webprefs.Fonts["standard"], wantInter) || !reflect.DeepEqual(doc1.Webkit.Webprefs.Fonts["sansserif"], wantInter) {
		t.Fatalf("Inter prefs fonts = %#v, want standard/sansserif=%#v", doc1.Webkit.Webprefs.Fonts, wantInter)
	}

	// Missing Latin font falls back safely to CJK fallback "PingFang SC"
	cmdCP2 := exec.Command("bash", "-c", cpSnippet)
	cmdCP2.Env = []string{
		"PATH=" + toolBin,
		"ANGE_CHROME_PREFS_FILE=" + prefsFile,
		"ANGE_FONT_FALLBACK=PingFang SC",
		"ANGE_FONT_LATIN_FALLBACK=NotInstalledFont",
	}
	if out, err := cmdCP2.CombinedOutput(); err != nil {
		t.Fatalf("chrome prefs missing latin fallback failed: %v\n%s", err, string(out))
	}
	var doc2 prefsDoc
	b2, _ := os.ReadFile(prefsFile)
	_ = json.Unmarshal(b2, &doc2)
	wantPF := map[string]string{"Zyyy": "PingFang SC", "Hans": "PingFang SC", "Hant": "PingFang SC"}
	if !reflect.DeepEqual(doc2.Webkit.Webprefs.Fonts["standard"], wantPF) || !reflect.DeepEqual(doc2.Webkit.Webprefs.Fonts["sansserif"], wantPF) {
		t.Fatalf("missing latin fallback prefs = %#v, want %#v", doc2.Webkit.Webprefs.Fonts, wantPF)
	}

	// Switching back to "" (follow CJK) aligns cleanly to "PingFang SC"
	cmdCP3 := exec.Command("bash", "-c", cpSnippet)
	cmdCP3.Env = []string{
		"PATH=" + toolBin,
		"ANGE_CHROME_PREFS_FILE=" + prefsFile,
		"ANGE_FONT_FALLBACK=PingFang SC",
		"ANGE_FONT_LATIN_FALLBACK=",
	}
	if out, err := cmdCP3.CombinedOutput(); err != nil {
		t.Fatalf("chrome prefs empty latin fallback failed: %v\n%s", err, string(out))
	}
	var doc3 prefsDoc
	b3, _ := os.ReadFile(prefsFile)
	_ = json.Unmarshal(b3, &doc3)
	if !reflect.DeepEqual(doc3.Webkit.Webprefs.Fonts["standard"], wantPF) || !reflect.DeepEqual(doc3.Webkit.Webprefs.Fonts["sansserif"], wantPF) {
		t.Fatalf("empty latin fallback prefs = %#v, want %#v", doc3.Webkit.Webprefs.Fonts, wantPF)
	}
}

func TestKeepaliveFontconfigBlockGeneratesGenericOnlyValidXML(t *testing.T) {
	scriptBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh"))
	if err != nil {
		t.Fatalf("ReadFile(20-chrome-keepalive.sh): %v", err)
	}
	raw := string(scriptBytes)
	startIdx := strings.Index(raw, "# BEGIN_ANGE_FONTCONFIG_SH")
	endIdx := strings.Index(raw, "# END_ANGE_FONTCONFIG_SH")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("missing BEGIN_ANGE_FONTCONFIG_SH / END_ANGE_FONTCONFIG_SH markers in 20-chrome-keepalive.sh")
	}
	block := raw[startIdx : endIdx+len("# END_ANGE_FONTCONFIG_SH")]
	if !strings.Contains(block, "/etc/fonts/conf.d/99-ange-fonts.conf") {
		t.Fatalf("expected default priority-99 target /etc/fonts/conf.d/99-ange-fonts.conf in configure_ange_fontconfig:\n%s", block)
	}
	snippet := "set -eu\n" + block + "\n"

	type fcAlias struct {
		Family string   `xml:"family"`
		Prefer []string `xml:"prefer>family"`
	}
	type fcTest struct {
		Name    string   `xml:"name,attr"`
		Qual    string   `xml:"qual,attr"`
		Compare string   `xml:"compare,attr"`
		Strings []string `xml:"string"`
		Consts  []string `xml:"const"`
	}
	type fcEdit struct {
		Name    string   `xml:"name,attr"`
		Mode    string   `xml:"mode,attr"`
		Binding string   `xml:"binding,attr"`
		Strings []string `xml:"string"`
		Consts  []string `xml:"const"`
	}
	type fcMatch struct {
		Target string   `xml:"target,attr"`
		Tests  []fcTest `xml:"test"`
		Edits  []fcEdit `xml:"edit"`
	}
	type fcRoot struct {
		XMLName xml.Name  `xml:"fontconfig"`
		Dirs    []string  `xml:"dir"`
		Aliases []fcAlias `xml:"alias"`
		Matches []fcMatch `xml:"match"`
	}

	verifyGeneratedXML := func(t *testing.T, label string, xmlBytes []byte, fontsMount string) {
		t.Helper()
		xmlText := string(xmlBytes)

		if strings.Contains(xmlText, `name="family" mode="assign"`) {
			t.Fatalf("[%s] 99-ange-fonts.conf MUST NOT use family mode=\"assign\":\n%s", label, xmlText)
		}

		var parsed fcRoot
		if err := xml.Unmarshal(xmlBytes, &parsed); err != nil {
			t.Fatalf("[%s] generated 99-ange-fonts.conf is invalid XML: %v\n%s", label, err, xmlText)
		}
		if len(parsed.Dirs) != 1 || parsed.Dirs[0] != fontsMount {
			t.Fatalf("[%s] parsed <dir> = %v, want [%q]", label, parsed.Dirs, fontsMount)
		}

		aliasMap := make(map[string][]string, len(parsed.Aliases))
		for _, a := range parsed.Aliases {
			aliasMap[a.Family] = a.Prefer
		}
		if len(aliasMap) != 5 {
			t.Fatalf("[%s] expected strictly 5 generic family aliases (sans-serif, system-ui, serif, monospace, ui-monospace), got %v", label, aliasMap)
		}
		for _, gen := range []string{"sans-serif", "system-ui"} {
			chain := aliasMap[gen]
			if len(chain) < 7 || chain[0] != "MiSans" || chain[1] != "HarmonyOS Sans SC" {
				t.Fatalf("[%s] %s alias chain = %v, want MiSans -> HarmonyOS Sans SC -> ...", label, gen, chain)
			}
			countMiSans := 0
			for _, f := range chain {
				if f == "MiSans" {
					countMiSans++
				}
			}
			if countMiSans != 1 {
				t.Fatalf("[%s] expected MiSans deduplicated to 1 entry in %s, got %d", label, gen, countMiSans)
			}
		}
		serif := aliasMap["serif"]
		if len(serif) < 6 || serif[0] != "Songti SC" || serif[1] != "SimSun" || serif[2] != "Noto Serif SC" || serif[3] != "Noto Serif CJK SC" {
			t.Fatalf("[%s] serif alias chain = %v", label, serif)
		}
		for _, gen := range []string{"monospace", "ui-monospace"} {
			mono := aliasMap[gen]
			if len(mono) < 4 || mono[0] != "SF Mono" || mono[1] != "JetBrains Mono" || mono[2] != "Noto Sans Mono CJK SC" {
				t.Fatalf("[%s] %s alias chain = %v", label, gen, mono)
			}
		}

		// Verify <match target="pattern"> rules:
		// 1) All 4 generic families (sans-serif, system-ui, serif, monospace) have strong prepend rules
		// 2) No <test> hijacks commercial/site font names (PingFang SC, Microsoft YaHei, Hiragino Sans GB, SF Pro, Segoe UI, Arial)
		forbiddenTestFamilies := map[string]bool{
			"pingfang sc":      true,
			"microsoft yahei":  true,
			"hiragino sans gb": true,
			"sf pro":           true,
			"segoe ui":         true,
			"arial":            true,
		}
		genericPrependChains := make(map[string][]string)
		zhPreemptGenerics := make(map[string]bool)
		zhMediumWeightRules := 0

		for _, m := range parsed.Matches {
			if m.Target != "pattern" {
				t.Fatalf("[%s] unexpected match target=%q, want pattern", label, m.Target)
			}
			for _, tc := range m.Tests {
				for _, s := range tc.Strings {
					if forbiddenTestFamilies[strings.ToLower(strings.TrimSpace(s))] {
						t.Fatalf("[%s] MUST NOT <test> or hijack concrete site font %q:\n%s", label, s, xmlText)
					}
				}
			}
			if len(m.Edits) != 1 {
				t.Fatalf("[%s] expected 1 <edit> per <match>, got %d", label, len(m.Edits))
			}
			ed := m.Edits[0]
			if ed.Name == "weight" {
				if ed.Mode != "assign" || !reflect.DeepEqual(ed.Consts, []string{"regular"}) || len(ed.Strings) != 0 {
					t.Fatalf("[%s] unexpected weight <edit>: %+v, want mode=assign const=[regular]", label, ed)
				}
				if len(m.Tests) != 3 ||
					m.Tests[0].Name != "lang" || m.Tests[0].Compare != "contains" || !reflect.DeepEqual(m.Tests[0].Strings, []string{"zh"}) ||
					m.Tests[1].Name != "weight" || m.Tests[1].Compare != "more" || !reflect.DeepEqual(m.Tests[1].Consts, []string{"regular"}) ||
					m.Tests[2].Name != "weight" || m.Tests[2].Compare != "less" || !reflect.DeepEqual(m.Tests[2].Consts, []string{"demibold"}) {
					t.Fatalf("[%s] unexpected zh weight normalization <test> clauses: %+v", label, m.Tests)
				}
				zhMediumWeightRules++
				continue
			}
			if ed.Name != "family" || ed.Mode != "prepend" || ed.Binding != "strong" {
				t.Fatalf("[%s] unexpected family <edit> attrs: %+v, want name=family mode=prepend binding=strong", label, ed)
			}
			if len(m.Tests) == 1 && m.Tests[0].Name == "family" && m.Tests[0].Qual == "any" && len(m.Tests[0].Strings) == 1 {
				genericPrependChains[m.Tests[0].Strings[0]] = ed.Strings
			} else if len(m.Tests) == 4 && m.Tests[0].Name == "lang" {
				zhPreemptGenerics[m.Tests[3].Strings[0]] = true
			}
		}

		if zhMediumWeightRules != 1 {
			t.Fatalf("[%s] expected exactly 1 zh medium (more regular & less demibold -> assign regular) rule, got %d:\n%s", label, zhMediumWeightRules, xmlText)
		}
		for _, gen := range []string{"sans-serif", "system-ui"} {
			chain := genericPrependChains[gen]
			if len(chain) < 7 || chain[0] != "MiSans" || chain[1] != "HarmonyOS Sans SC" {
				t.Fatalf("[%s] missing or invalid strong prepend <match> for %s: %v", label, gen, chain)
			}
		}
		if chain := genericPrependChains["serif"]; len(chain) < 6 || chain[0] != "Songti SC" || chain[2] != "Noto Serif SC" {
			t.Fatalf("[%s] missing or invalid strong prepend <match> for serif: %v", label, chain)
		}
		for _, gen := range []string{"monospace", "ui-monospace"} {
			if chain := genericPrependChains[gen]; len(chain) < 4 || chain[0] != "SF Mono" || chain[2] != "Noto Sans Mono CJK SC" {
				t.Fatalf("[%s] missing or invalid strong prepend <match> for %s: %v", label, gen, chain)
			}
		}
		for _, gen := range []string{"sans-serif", "serif", "monospace"} {
			if !zhPreemptGenerics[gen] {
				t.Fatalf("[%s] missing zh 70-fonts-noto-cjk preempt <match> for %s", label, gen)
			}
		}
	}

	// 1. Test Python3 generator path
	tmpDir := t.TempDir()
	fontsMount := filepath.Join(tmpDir, "ange-fonts")
	if err := os.MkdirAll(fontsMount, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	outConfPy := filepath.Join(tmpDir, "conf.d", "99-ange-fonts.conf")

	cmdPy := exec.Command("bash", "-c", snippet)
	cmdPy.Env = append(os.Environ(),
		"ANGE_FONTS_MOUNT_DIR="+fontsMount,
		"ANGE_FONTCONFIG_OUT="+outConfPy,
		"ANGE_FONT_FALLBACK=MiSans",
		"ANGE_SKIP_FC_CACHE=1",
	)
	if out, err := cmdPy.CombinedOutput(); err != nil {
		t.Fatalf("python3 fontconfig snippet failed: %v\noutput: %s", err, string(out))
	}
	xmlBytesPy, err := os.ReadFile(outConfPy)
	if err != nil {
		t.Fatalf("ReadFile(99-ange-fonts.conf): %v", err)
	}
	verifyGeneratedXML(t, "python3", xmlBytesPy, fontsMount)

	// 2. Test POSIX shell fallback path (when python3 is absent from PATH)
	noPyBin := filepath.Join(tmpDir, "no-py-bin")
	if err := os.MkdirAll(noPyBin, 0o755); err != nil {
		t.Fatalf("MkdirAll(noPyBin): %v", err)
	}
	for _, tool := range []string{"dirname", "mkdir", "printf", "tr", "awk", "cut", "sed", "chmod", "mv", "grep", "rm"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			_ = os.Symlink(p, filepath.Join(noPyBin, tool))
		}
	}
	outConfSh := filepath.Join(tmpDir, "conf-sh.d", "99-ange-fonts.conf")
	cmdSh := exec.Command("bash", "-c", snippet)
	cmdSh.Env = []string{
		"PATH=" + noPyBin,
		"ANGE_FONTS_MOUNT_DIR=" + fontsMount,
		"ANGE_FONTCONFIG_OUT=" + outConfSh,
		"ANGE_FONT_FALLBACK=MiSans",
		"ANGE_SKIP_FC_CACHE=1",
	}
	if out, err := cmdSh.CombinedOutput(); err != nil {
		t.Fatalf("POSIX fallback fontconfig snippet failed: %v\noutput: %s", err, string(out))
	}
	xmlBytesSh, err := os.ReadFile(outConfSh)
	if err != nil {
		t.Fatalf("ReadFile(POSIX 99-ange-fonts.conf): %v", err)
	}
	verifyGeneratedXML(t, "posix-sh", xmlBytesSh, fontsMount)
}

func TestDownloadFontsScriptLightRegularBoldWeightsAndStaleCleanup(t *testing.T) {
	scriptPath := filepath.Join("..", "..", "deploy", "scripts", "download-fonts.sh")
	fi, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatalf("Stat(download-fonts.sh): %v", err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("download-fonts.sh mode = %04o, want 0755", fi.Mode().Perm())
	}
	rawBytes, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("ReadFile(download-fonts.sh): %v", err)
	}
	src := string(rawBytes)
	for _, wantExtract := range []string{
		`"HarmonyOS_Sans_SC_Light.ttf|HarmonyOS_Sans_SC_Regular.ttf|HarmonyOS_Sans_SC_Bold.ttf"`,
		`"MiSans-Light.ttf|MiSans-Regular.ttf|MiSans-Bold.ttf"`,
		`"NotoSerifSC-Regular.otf|NotoSerifSC-Bold.otf"`,
		`"InterVariable.ttf|InterVariable-Italic.ttf"`,
		`"JetBrainsMono-Regular.ttf|JetBrainsMono-Bold.ttf"`,
	} {
		if !strings.Contains(src, wantExtract) {
			t.Fatalf("download-fonts.sh missing expected extract pattern %s", wantExtract)
		}
	}

	// Offline execution check: seed marker fonts + retired intermediate weight files and confirm retired weights are pruned
	tmpRoot := t.TempDir()
	builtinDir := filepath.Join(tmpRoot, "builtin")
	if err := os.MkdirAll(builtinDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(builtinDir): %v", err)
	}
	keptFiles := []string{
		"HarmonyOS_Sans_SC_Light.ttf",
		"HarmonyOS_Sans_SC_Regular.ttf",
		"HarmonyOS_Sans_SC_Bold.ttf",
		"MiSans-Light.ttf",
		"MiSans-Regular.ttf",
		"MiSans-Bold.ttf",
		"NotoSerifSC-Regular.otf",
		"NotoSerifSC-Bold.otf",
		"InterVariable.ttf",
		"JetBrainsMono-Regular.ttf",
		"JetBrainsMono-Bold.ttf",
	}
	retiredFiles := []string{
		"HarmonyOS_Sans_SC_Medium.ttf",
		"MiSans-ExtraLight.ttf",
		"MiSans-Medium.ttf",
		"MiSans-Semibold.ttf",
		"NotoSerifSC-Medium.otf",
		"NotoSerifSC-SemiBold.otf",
	}
	for _, f := range append(append([]string{}, keptFiles...), retiredFiles...) {
		if err := os.WriteFile(filepath.Join(builtinDir, f), []byte("stub"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", f, err)
		}
	}

	cmd := exec.Command("sh", scriptPath, "--dir", tmpRoot)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("sh download-fonts.sh --dir failed offline: %v\n%s", runErr, string(out))
	}
	for _, retired := range retiredFiles {
		if _, stErr := os.Stat(filepath.Join(builtinDir, retired)); !os.IsNotExist(stErr) {
			t.Fatalf("expected retired intermediate weight %s to be pruned, stat err=%v", retired, stErr)
		}
	}
	for _, kept := range keptFiles {
		if _, stErr := os.Stat(filepath.Join(builtinDir, kept)); stErr != nil {
			t.Fatalf("expected kept weight %s to remain intact, stat err=%v", kept, stErr)
		}
	}
}

func TestKeepaliveChromePrefsWebkitFontsAndTranslateLanguages(t *testing.T) {
	scriptBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "init", "20-chrome-keepalive.sh"))
	if err != nil {
		t.Fatalf("ReadFile(20-chrome-keepalive.sh): %v", err)
	}
	raw := string(scriptBytes)
	startIdx := strings.Index(raw, "# BEGIN_ANGE_CHROME_PREFS_SH")
	endIdx := strings.Index(raw, "# END_ANGE_CHROME_PREFS_SH")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("missing BEGIN_ANGE_CHROME_PREFS_SH / END_ANGE_CHROME_PREFS_SH markers in 20-chrome-keepalive.sh")
	}
	snippet := "set -eu\n" + raw[startIdx:endIdx+len("# END_ANGE_CHROME_PREFS_SH")] + "\n"

	tmpDir := t.TempDir()
	noFcBin := filepath.Join(tmpDir, "no-fc-bin")
	if err := os.MkdirAll(noFcBin, 0o755); err != nil {
		t.Fatalf("MkdirAll(noFcBin): %v", err)
	}
	for _, tool := range []string{"dirname", "mkdir", "chown", "python3"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			if tool == "python3" && strings.Contains(p, ".local/bin") {
				if _, stErr := os.Stat("/usr/bin/python3"); stErr == nil {
					p = "/usr/bin/python3"
				}
			}
			_ = os.Symlink(p, filepath.Join(noFcBin, tool))
		}
	}

	type prefsDoc struct {
		Profile                   map[string]any `json:"profile"`
		TranslateBlockedLanguages []string       `json:"translate_blocked_languages"`
		Webkit                    struct {
			Webprefs struct {
				DefaultFontSize int                          `json:"default_font_size"`
				Fonts           map[string]map[string]string `json:"fonts"`
			} `json:"webprefs"`
		} `json:"webkit"`
	}

	// Subcase A: Brand-new workspace where Default/Preferences does NOT exist yet (no fc-list -> defaults to Noto Serif SC)
	freshPrefs := filepath.Join(tmpDir, "fresh-profile", "Default", "Preferences")
	cmdFresh := exec.Command("bash", "-c", snippet)
	cmdFresh.Env = []string{
		"PATH=" + noFcBin,
		"ANGE_CHROME_PREFS_FILE=" + freshPrefs,
	}
	if out, err := cmdFresh.CombinedOutput(); err != nil {
		t.Fatalf("fresh Preferences snippet failed: %v\noutput: %s", err, string(out))
	}
	rawFresh, err := os.ReadFile(freshPrefs)
	if err != nil {
		t.Fatalf("expected fresh Preferences created at %s: %v", freshPrefs, err)
	}
	var docFresh prefsDoc
	if err := json.Unmarshal(rawFresh, &docFresh); err != nil {
		t.Fatalf("Unmarshal(fresh Preferences): %v\n%s", err, string(rawFresh))
	}
	if !reflect.DeepEqual(docFresh.TranslateBlockedLanguages, []string{"zh-CN", "zh"}) {
		t.Fatalf("fresh translate_blocked_languages = %v, want [zh-CN zh]", docFresh.TranslateBlockedLanguages)
	}
	wantFreshFonts := map[string]map[string]string{
		"standard":  {"Zyyy": "HarmonyOS Sans SC", "Hans": "HarmonyOS Sans SC", "Hant": "HarmonyOS Sans SC"},
		"sansserif": {"Zyyy": "HarmonyOS Sans SC", "Hans": "HarmonyOS Sans SC", "Hant": "HarmonyOS Sans SC"},
		"serif":     {"Hans": "Noto Serif SC", "Hant": "Noto Serif SC"},
		"fixed":     {"Zyyy": "Noto Sans Mono CJK SC", "Hans": "Noto Sans Mono CJK SC", "Hant": "Noto Sans Mono CJK SC"},
	}
	if !reflect.DeepEqual(docFresh.Webkit.Webprefs.Fonts, wantFreshFonts) {
		t.Fatalf("fresh webkit.webprefs.fonts = %#v, want %#v", docFresh.Webkit.Webprefs.Fonts, wantFreshFonts)
	}

	// Subcase B: Existing Preferences with user settings + custom ANGE_FONT_FALLBACK=MiSans + fc-list detecting Songti SC
	fakeFcBin := filepath.Join(tmpDir, "fake-fc-bin")
	if err := os.MkdirAll(fakeFcBin, 0o755); err != nil {
		t.Fatalf("MkdirAll(fakeFcBin): %v", err)
	}
	fakeFcList := filepath.Join(fakeFcBin, "fc-list")
	fakeScript := "#!/bin/sh\nprintf 'Noto Sans CJK SC\\nNoto Serif CJK SC\\nSongti SC,宋体\\\\-简\\n'\n"
	if err := os.WriteFile(fakeFcList, []byte(fakeScript), 0o755); err != nil {
		t.Fatalf("WriteFile(fake fc-list): %v", err)
	}

	existingPrefs := filepath.Join(tmpDir, "existing-profile", "Default", "Preferences")
	if err := os.MkdirAll(filepath.Dir(existingPrefs), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	seedJSON := `{
  "profile": {"name": "Alice"},
  "translate_blocked_languages": ["en", "zh-CN"],
  "webkit": {
    "webprefs": {
      "default_font_size": 16,
      "fonts": {
        "standard": {"Jpan": "Noto Sans CJK JP", "Hans": "Noto Sans CJK SC"},
        "serif": {"Zyyy": "Liberation Serif"}
      }
    }
  }
}`
	if err := os.WriteFile(existingPrefs, []byte(seedJSON), 0o644); err != nil {
		t.Fatalf("WriteFile(seed Preferences): %v", err)
	}

	cmdExisting := exec.Command("bash", "-c", snippet)
	cmdExisting.Env = []string{
		"PATH=" + fakeFcBin + ":" + noFcBin,
		"ANGE_CHROME_PREFS_FILE=" + existingPrefs,
		"ANGE_FONT_FALLBACK=MiSans",
	}
	if out, err := cmdExisting.CombinedOutput(); err != nil {
		t.Fatalf("existing Preferences snippet failed: %v\noutput: %s", err, string(out))
	}

	rawExisting, err := os.ReadFile(existingPrefs)
	if err != nil {
		t.Fatalf("ReadFile(existing Preferences): %v", err)
	}
	var docExisting prefsDoc
	if err := json.Unmarshal(rawExisting, &docExisting); err != nil {
		t.Fatalf("Unmarshal(existing Preferences): %v\n%s", err, string(rawExisting))
	}
	if docExisting.Profile["name"] != "Alice" || docExisting.Webkit.Webprefs.DefaultFontSize != 16 {
		t.Fatalf("existing profile/webprefs keys corrupted: %+v", docExisting)
	}
	if !reflect.DeepEqual(docExisting.TranslateBlockedLanguages, []string{"en", "zh-CN", "zh"}) {
		t.Fatalf("existing translate_blocked_languages = %v, want [en zh-CN zh]", docExisting.TranslateBlockedLanguages)
	}
	wantExistingFonts := map[string]map[string]string{
		"standard":  {"Jpan": "Noto Sans CJK JP", "Zyyy": "MiSans", "Hans": "MiSans", "Hant": "MiSans"},
		"sansserif": {"Zyyy": "MiSans", "Hans": "MiSans", "Hant": "MiSans"},
		"serif":     {"Zyyy": "Liberation Serif", "Hans": "Songti SC", "Hant": "Songti SC"},
		"fixed":     {"Zyyy": "Noto Sans Mono CJK SC", "Hans": "Noto Sans Mono CJK SC", "Hant": "Noto Sans Mono CJK SC"},
	}
	if !reflect.DeepEqual(docExisting.Webkit.Webprefs.Fonts, wantExistingFonts) {
		t.Fatalf("existing webkit.webprefs.fonts = %#v, want %#v", docExisting.Webkit.Webprefs.Fonts, wantExistingFonts)
	}

	// Verify idempotency on second run (no rewrite when already aligned)
	stBefore, err := os.Stat(existingPrefs)
	if err != nil {
		t.Fatalf("Stat before idempotent run: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	cmdIdemp := exec.Command("bash", "-c", snippet)
	cmdIdemp.Env = cmdExisting.Env
	if out, err := cmdIdemp.CombinedOutput(); err != nil {
		t.Fatalf("idempotent Preferences snippet failed: %v\noutput: %s", err, string(out))
	}
	stAfter, err := os.Stat(existingPrefs)
	if err != nil {
		t.Fatalf("Stat after idempotent run: %v", err)
	}
	if !stAfter.ModTime().Equal(stBefore.ModTime()) {
		t.Fatalf("expected idempotent no-op when Preferences already aligned, mtime changed %v -> %v", stBefore.ModTime(), stAfter.ModTime())
	}

	// Subcase C: Monospace fontconfig (Python3 & POSIX) + Chrome Preferences fixed priority (Auto -> SF Mono > JetBrains Mono; Explicit overrides Auto)
	fcStart := strings.Index(raw, "# BEGIN_ANGE_FONTCONFIG_SH")
	fcEnd := strings.Index(raw, "# END_ANGE_FONTCONFIG_SH")
	fcSnippet := "set -eu\n" + raw[fcStart:fcEnd+len("# END_ANGE_FONTCONFIG_SH")] + "\n"
	type fcAlias struct {
		Family string   `xml:"family"`
		Prefer []string `xml:"prefer>family"`
	}
	type fcRoot struct {
		XMLName xml.Name  `xml:"fontconfig"`
		Aliases []fcAlias `xml:"alias"`
	}
	fontsMount := filepath.Join(tmpDir, "mono-fonts")
	_ = os.MkdirAll(fontsMount, 0o755)
	verifyMonoXML := func(label string, xmlBytes []byte, wantPrefix []string) {
		t.Helper()
		var parsed fcRoot
		if err := xml.Unmarshal(xmlBytes, &parsed); err != nil {
			t.Fatalf("[%s] invalid XML: %v", label, err)
		}
		am := make(map[string][]string, len(parsed.Aliases))
		for _, a := range parsed.Aliases {
			am[a.Family] = a.Prefer
		}
		for _, gen := range []string{"monospace", "ui-monospace"} {
			chain := am[gen]
			if len(chain) < len(wantPrefix) || !reflect.DeepEqual(chain[:len(wantPrefix)], wantPrefix) {
				t.Fatalf("[%s] %s chain = %v, want prefix %v", label, gen, chain, wantPrefix)
			}
		}
	}
	outMonoPy := filepath.Join(tmpDir, "conf.d", "99-mono-py.conf")
	cmdMonoPy := exec.Command("bash", "-c", fcSnippet)
	cmdMonoPy.Env = append(os.Environ(),
		"ANGE_FONTS_MOUNT_DIR="+fontsMount,
		"ANGE_FONTCONFIG_OUT="+outMonoPy,
		"ANGE_FONT_MONO_FALLBACK=Geist Mono",
		"ANGE_SKIP_FC_CACHE=1",
	)
	if out, err := cmdMonoPy.CombinedOutput(); err != nil {
		t.Fatalf("python3 mono fontconfig failed: %v\n%s", err, string(out))
	}
	xmlMonoPy, _ := os.ReadFile(outMonoPy)
	verifyMonoXML("python3-mono", xmlMonoPy, []string{"Geist Mono", "SF Mono", "JetBrains Mono"})

	noPyBin := filepath.Join(tmpDir, "mono-no-py")
	_ = os.MkdirAll(noPyBin, 0o755)
	for _, tool := range []string{"dirname", "mkdir", "printf", "tr", "awk", "cut", "sed", "chmod", "mv", "grep", "rm"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			_ = os.Symlink(p, filepath.Join(noPyBin, tool))
		}
	}
	outMonoSh := filepath.Join(tmpDir, "conf.d", "99-mono-sh.conf")
	cmdMonoSh := exec.Command("bash", "-c", fcSnippet)
	cmdMonoSh.Env = []string{
		"PATH=" + noPyBin,
		"ANGE_FONTS_MOUNT_DIR=" + fontsMount,
		"ANGE_FONTCONFIG_OUT=" + outMonoSh,
		"ANGE_FONT_MONO_FALLBACK=Geist Mono",
		"ANGE_SKIP_FC_CACHE=1",
	}
	if out, err := cmdMonoSh.CombinedOutput(); err != nil {
		t.Fatalf("posix mono fontconfig failed: %v\n%s", err, string(out))
	}
	xmlMonoSh, _ := os.ReadFile(outMonoSh)
	verifyMonoXML("posix-mono", xmlMonoSh, []string{"Geist Mono", "SF Mono", "JetBrains Mono"})

	monoFcBin := filepath.Join(tmpDir, "mono-fc-bin")
	_ = os.MkdirAll(monoFcBin, 0o755)
	monoPrefs := filepath.Join(tmpDir, "mono-profile", "Default", "Preferences")
	// 1) Auto with JetBrains Mono installed -> fixed resolves to JetBrains Mono
	_ = os.WriteFile(filepath.Join(monoFcBin, "fc-list"), []byte("#!/bin/sh\nprintf 'JetBrains Mono\\nNoto Sans Mono CJK SC\\n'\n"), 0o755)
	cmdM1 := exec.Command("bash", "-c", snippet)
	cmdM1.Env = []string{"PATH=" + monoFcBin + ":" + noFcBin, "ANGE_CHROME_PREFS_FILE=" + monoPrefs}
	if out, err := cmdM1.CombinedOutput(); err != nil {
		t.Fatalf("mono prefs auto JB failed: %v\n%s", err, string(out))
	}
	var docM1 prefsDoc
	bM1, _ := os.ReadFile(monoPrefs)
	_ = json.Unmarshal(bM1, &docM1)
	wantJB := map[string]string{"Zyyy": "JetBrains Mono", "Hans": "JetBrains Mono", "Hant": "JetBrains Mono"}
	if !reflect.DeepEqual(docM1.Webkit.Webprefs.Fonts["fixed"], wantJB) {
		t.Fatalf("auto JB fixed = %#v, want %#v", docM1.Webkit.Webprefs.Fonts["fixed"], wantJB)
	}
	// 2) Auto with SF Mono + JetBrains Mono installed -> fixed prefers SF Mono
	_ = os.WriteFile(filepath.Join(monoFcBin, "fc-list"), []byte("#!/bin/sh\nprintf 'SF Mono\\nJetBrains Mono\\nNoto Sans Mono CJK SC\\n'\n"), 0o755)
	cmdM2 := exec.Command("bash", "-c", snippet)
	cmdM2.Env = []string{"PATH=" + monoFcBin + ":" + noFcBin, "ANGE_CHROME_PREFS_FILE=" + monoPrefs}
	if out, err := cmdM2.CombinedOutput(); err != nil {
		t.Fatalf("mono prefs auto SF failed: %v\n%s", err, string(out))
	}
	var docM2 prefsDoc
	bM2, _ := os.ReadFile(monoPrefs)
	_ = json.Unmarshal(bM2, &docM2)
	wantSF := map[string]string{"Zyyy": "SF Mono", "Hans": "SF Mono", "Hant": "SF Mono"}
	if !reflect.DeepEqual(docM2.Webkit.Webprefs.Fonts["fixed"], wantSF) {
		t.Fatalf("auto SF fixed = %#v, want %#v", docM2.Webkit.Webprefs.Fonts["fixed"], wantSF)
	}
	// 3) Explicit ANGE_FONT_MONO_FALLBACK=JetBrains Mono overrides SF Mono
	cmdM3 := exec.Command("bash", "-c", snippet)
	cmdM3.Env = []string{"PATH=" + monoFcBin + ":" + noFcBin, "ANGE_CHROME_PREFS_FILE=" + monoPrefs, "ANGE_FONT_MONO_FALLBACK=JetBrains Mono"}
	if out, err := cmdM3.CombinedOutput(); err != nil {
		t.Fatalf("mono prefs explicit JB failed: %v\n%s", err, string(out))
	}
	var docM3 prefsDoc
	bM3, _ := os.ReadFile(monoPrefs)
	_ = json.Unmarshal(bM3, &docM3)
	if !reflect.DeepEqual(docM3.Webkit.Webprefs.Fonts["fixed"], wantJB) {
		t.Fatalf("explicit JB fixed = %#v, want %#v", docM3.Webkit.Webprefs.Fonts["fixed"], wantJB)
	}
}

func TestDockerfilePrebundlesBuiltinFontsDockerignoreAndUnzipWhitespaceFallback(t *testing.T) {
	dockerfilePath := filepath.Join("..", "..", "Dockerfile")
	dockerfileBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("ReadFile(Dockerfile): %v", err)
	}
	dockerfileSrc := string(dockerfileBytes)
	for _, wantToken := range []string{
		"FROM --platform=$BUILDPLATFORM alpine:3.21 AS fonts",
		"COPY deploy/scripts/download-fonts.sh /tmp/download-fonts.sh",
		"sh /tmp/download-fonts.sh --dir /bundled-fonts",
		"FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder",
		"GOOS=${TARGETOS} GOARCH=${TARGETARCH}",
		"FROM scratch",
		"COPY --from=fonts /bundled-fonts/builtin /builtin-fonts",
		"USER 65534:65534",
	} {
		if !strings.Contains(dockerfileSrc, wantToken) {
			t.Fatalf("Dockerfile missing required token %q", wantToken)
		}
	}

	dockerignorePath := filepath.Join("..", "..", ".dockerignore")
	dockerignoreBytes, err := os.ReadFile(dockerignorePath)
	if err != nil {
		t.Fatalf("ReadFile(.dockerignore): %v", err)
	}
	dockerignoreSrc := string(dockerignoreBytes)
	for _, wantIgnore := range []string{
		".git",
		".github",
		".gemini-task",
		".stitch",
		"deploy/data",
		"deploy/.env",
		"data",
		"docs/screenshots",
		"*.log",
		".DS_Store",
		"/ange-chrome",
		"/bin",
		"/dist",
	} {
		if !strings.Contains(dockerignoreSrc, wantIgnore) {
			t.Fatalf(".dockerignore missing required exclusion %q", wantIgnore)
		}
	}

	// Offline test of download-fonts.sh unzip fallback when internal zip paths AND temp/output dirs contain spaces
	if _, lookErr := exec.LookPath("unzip"); lookErr != nil {
		t.Skip("unzip not found on host, skipping unzip fallback whitespace test")
	}
	scriptBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "scripts", "download-fonts.sh"))
	if err != nil {
		t.Fatalf("ReadFile(download-fonts.sh): %v", err)
	}
	rawScript := string(scriptBytes)
	startIdx := strings.Index(rawScript, "extract_matching_fonts() {")
	endIdx := strings.Index(rawScript, "install_font_pack() {")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("failed to locate extract_matching_fonts() block in download-fonts.sh")
	}
	extractFunc := rawScript[startIdx:endIdx]

	spaceBase := filepath.Join(t.TempDir(), "dir with spaces")
	tmpSpaceDir := filepath.Join(spaceBase, "tmp extract area")
	outSpaceDir := filepath.Join(spaceBase, "out builtin fonts")
	noPyBin := filepath.Join(spaceBase, "no-py-bin")
	for _, d := range []string{tmpSpaceDir, outSpaceDir, noPyBin} {
		if mkErr := os.MkdirAll(d, 0o755); mkErr != nil {
			t.Fatalf("MkdirAll(%s): %v", d, mkErr)
		}
	}
	for _, tool := range []string{"unzip", "find", "basename", "cp", "chmod", "mv", "rm", "mkdir"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			_ = os.Symlink(p, filepath.Join(noPyBin, tool))
		}
	}

	zipPath := filepath.Join(spaceBase, "HarmonyOS Sans Archive.zip")
	zfOut, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("Create(zipPath): %v", err)
	}
	zw := zip.NewWriter(zfOut)
	for entryPath, content := range map[string]string{
		"HarmonyOS Sans/HarmonyOS Sans SC/HarmonyOS_Sans_SC_Regular.ttf": "font-regular-bytes",
		"HarmonyOS Sans/Chinese Fonts/HarmonyOS_Sans_SC_Bold.ttf":        "font-bold-bytes",
		"HarmonyOS Sans/Unused Folder/HarmonyOS_Sans_SC_Medium.ttf":      "should-not-extract",
	} {
		w, wErr := zw.Create(entryPath)
		if wErr != nil {
			t.Fatalf("zw.Create(%s): %v", entryPath, wErr)
		}
		if _, wErr := w.Write([]byte(content)); wErr != nil {
			t.Fatalf("zw.Write(%s): %v", entryPath, wErr)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zw.Close: %v", err)
	}
	if err := zfOut.Close(); err != nil {
		t.Fatalf("zfOut.Close: %v", err)
	}

	runSnippet := "set -eu\nTMP_DIR=\"$TEST_TMP_DIR\"\n" + extractFunc +
		"\nextract_matching_fonts \"$TEST_ZIP\" \"$TEST_OUT\" \"HarmonyOS_Sans_SC_Regular.ttf|HarmonyOS_Sans_SC_Bold.ttf\"\n"
	cmd := exec.Command("sh", "-c", runSnippet)
	cmd.Env = []string{
		"PATH=" + noPyBin,
		"TEST_TMP_DIR=" + tmpSpaceDir,
		"TEST_ZIP=" + zipPath,
		"TEST_OUT=" + outSpaceDir,
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("unzip whitespace fallback failed: %v\noutput: %s", err, string(out))
	}
	if !strings.Contains(string(out), "已提取 2 个字体文件") {
		t.Fatalf("expected count 2 in output, got: %s", string(out))
	}
	for wantFile, wantBody := range map[string]string{
		"HarmonyOS_Sans_SC_Regular.ttf": "font-regular-bytes",
		"HarmonyOS_Sans_SC_Bold.ttf":    "font-bold-bytes",
	} {
		gotBytes, rdErr := os.ReadFile(filepath.Join(outSpaceDir, wantFile))
		if rdErr != nil || string(gotBytes) != wantBody {
			t.Fatalf("extracted %s = (%q, %v), want %q", wantFile, string(gotBytes), rdErr, wantBody)
		}
	}
	if _, stErr := os.Stat(filepath.Join(outSpaceDir, "HarmonyOS_Sans_SC_Medium.ttf")); !os.IsNotExist(stErr) {
		t.Fatalf("unexpected non-matching font extracted: %v", stErr)
	}
}
