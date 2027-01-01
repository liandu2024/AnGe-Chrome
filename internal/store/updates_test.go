package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestUpdateUpdateSettingsIsolationValidationStatelessAndAudit(t *testing.T) {
	dataDir := t.TempDir()
	st, err := Open(Options{
		DataDir:         dataDir,
		FlushInterval:   time.Hour,
		DefaultSettings: DefaultRuntimeSettings(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. UpdateUpdateSettings atomically updates Updates without mutating other RuntimeSettings fields
	savedUpd, err := st.UpdateUpdateSettings(UpdateSettings{
		ChromeAutoUpdate:      true,
		ChromeScheduleFreq:    UpdateFreqDaily,
		ChromeScheduleWeekday: 4,
		ChromeScheduleHour:    3,
		ChromePruneOldImages:  false,
	}, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateUpdateSettings: %v", err)
	}
	if !savedUpd.Configured ||
		!savedUpd.ChromeAutoUpdate ||
		savedUpd.ChromeScheduleFreq != UpdateFreqDaily ||
		savedUpd.ChromeScheduleWeekday != 4 ||
		savedUpd.ChromeScheduleHour != 3 ||
		savedUpd.ChromePruneOldImages {
		t.Fatalf("unexpected saved UpdateSettings: %+v", savedUpd)
	}

	// Verify audit entry recorded with formatUpdatesAuditSummary
	audits := st.ListAudit(AuditCategoryControl, 10)
	foundAudit := false
	for _, a := range audits {
		if a.Action == "SETTINGS_UPDATE" && strings.Contains(a.Detail, "每天03:00") && strings.Contains(a.Detail, "旧镜像:保留") {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected SETTINGS_UPDATE audit entry summarizing update schedule, got %+v", audits)
	}

	// 2. Saving general RuntimeSettings with omitted Updates (zero value, Configured=false) MUST preserve savedUpd!
	cur := st.GetSettings()
	cur.MaxActiveBrowsers = 5
	cur.IdleTimeoutMin = 25
	cur.Updates = UpdateSettings{} // simulate PUT /admin/api/settings omitting updates
	afterGeneral, err := st.UpdateSettings(cur, "127.0.0.1")
	if err != nil {
		t.Fatalf("UpdateSettings(omitting Updates): %v", err)
	}
	if afterGeneral.MaxActiveBrowsers != 5 || afterGeneral.IdleTimeoutMin != 25 {
		t.Fatalf("general settings did not update: %+v", afterGeneral)
	}
	if afterGeneral.Updates != savedUpd {
		t.Fatalf("UpdateSettings omitting Updates overwrote Updates: got %+v, want %+v", afterGeneral.Updates, savedUpd)
	}

	// 3. Reload from disk confirms persistence of both general settings and independent UpdateSettings
	if err := st.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	stReload, err := Open(Options{
		DataDir:         dataDir,
		FlushInterval:   time.Hour,
		DefaultSettings: DefaultRuntimeSettings(),
	})
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	defer func() { _ = stReload.Close() }()
	if got := stReload.GetSettings().Updates; got != savedUpd {
		t.Fatalf("reloaded UpdateSettings = %+v, want %+v", got, savedUpd)
	}

	// 4. Validation errors on invalid freq, weekday, or hour
	if _, err := st.UpdateUpdateSettings(UpdateSettings{ChromeScheduleFreq: "monthly", ChromeScheduleHour: 4}, "127.0.0.1"); !errors.Is(err, ErrInvalidUpdateFreq) {
		t.Fatalf("expected ErrInvalidUpdateFreq, got %v", err)
	}
	if _, err := st.UpdateUpdateSettings(UpdateSettings{ChromeScheduleFreq: UpdateFreqWeekly, ChromeScheduleWeekday: 7, ChromeScheduleHour: 4}, "127.0.0.1"); !errors.Is(err, ErrInvalidUpdateWeekday) {
		t.Fatalf("expected ErrInvalidUpdateWeekday, got %v", err)
	}
	if _, err := st.UpdateUpdateSettings(UpdateSettings{ChromeScheduleFreq: UpdateFreqWeekly, ChromeScheduleWeekday: 0, ChromeScheduleHour: 24}, "127.0.0.1"); !errors.Is(err, ErrInvalidUpdateHour) {
		t.Fatalf("expected ErrInvalidUpdateHour, got %v", err)
	}

	// 5. Stateless mode returns ErrStatelessReadOnly
	stStateless, err := Open(Options{
		Stateless:       true,
		DefaultSettings: DefaultRuntimeSettings(),
	})
	if err != nil {
		t.Fatalf("Open(Stateless): %v", err)
	}
	defer func() { _ = stStateless.Close() }()
	if _, err := stStateless.UpdateUpdateSettings(DefaultUpdateSettings(), "127.0.0.1"); !errors.Is(err, ErrStatelessReadOnly) {
		t.Fatalf("expected ErrStatelessReadOnly in stateless mode, got %v", err)
	}
}

func TestPartialUpdateJSONRecognizesExplicitFalseAndMidnight(t *testing.T) {
	for _, payload := range []string{`{"chromeAutoUpdate":false}`, `{"chromePruneOldImages":false}`, `{"chromeScheduleHour":0}`} {
		var upd UpdateSettings
		if err := json.Unmarshal([]byte(payload), &upd); err != nil {
			t.Fatal(err)
		}
		if !upd.Configured {
			t.Errorf("treated explicit zero as omitted: %s", payload)
		}
	}
	var legacy UpdateSettings
	data, err := json.Marshal(UpdateSettings{})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &legacy); err != nil || legacy.Configured {
		t.Errorf("legacy unconfigured updates changed: %+v err=%v", legacy, err)
	}
}
