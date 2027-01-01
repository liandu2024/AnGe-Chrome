package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	UpdateFreqDaily  = "daily"
	UpdateFreqWeekly = "weekly"

	DefaultUpdateWeekday = 0 // Sunday (0..6)
	DefaultUpdateHour    = 4 // 04:00 (0..23)
)

var (
	ErrInvalidUpdateFreq    = errors.New("invalid chromeScheduleFreq: must be \"daily\" or \"weekly\"")
	ErrInvalidUpdateWeekday = errors.New("invalid chromeScheduleWeekday: must be between 0 and 6")
	ErrInvalidUpdateHour    = errors.New("invalid chromeScheduleHour: must be between 0 and 23")
)

// UpdateSettings configures low-peak automatic updates and old-image pruning for cloud Chrome.
type UpdateSettings struct {
	Configured            bool   `json:"configured,omitempty"`
	ChromeAutoUpdate      bool   `json:"chromeAutoUpdate"`
	ChromeScheduleFreq    string `json:"chromeScheduleFreq"`
	ChromeScheduleWeekday int    `json:"chromeScheduleWeekday"`
	ChromeScheduleHour    int    `json:"chromeScheduleHour"`
	ChromePruneOldImages  bool   `json:"chromePruneOldImages"`
}

// DefaultUpdateSettings returns the canonical default update policy
// (weekly on Sunday at 04:00, auto-update enabled, prune old images enabled).
func DefaultUpdateSettings() UpdateSettings {
	return UpdateSettings{
		Configured:            true,
		ChromeAutoUpdate:      true,
		ChromeScheduleFreq:    UpdateFreqWeekly,
		ChromeScheduleWeekday: DefaultUpdateWeekday,
		ChromeScheduleHour:    DefaultUpdateHour,
		ChromePruneOldImages:  true,
	}
}

// UnmarshalJSON marks Configured=true whenever a non-empty JSON object is supplied for "updates"
// (even if a caller omits "configured":true and sets booleans to false or weekday/hour to 0),
// while leaving omitted/empty objects as Configured=false so legacy state.json backfills defaults.
func (u *UpdateSettings) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*u = UpdateSettings{}
		return nil
	}
	type rawUpdateSettings UpdateSettings
	var raw rawUpdateSettings
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(trimmed, &fields)
	out := UpdateSettings(raw)
	_, hasConfigured := fields["configured"]
	// Only the complete encoding of UpdateSettings{} is the legacy unset sentinel.
	// A partial object containing false or midnight is an explicit setting.
	_, hasAuto := fields["chromeAutoUpdate"]
	_, hasFreq := fields["chromeScheduleFreq"]
	_, hasWeekday := fields["chromeScheduleWeekday"]
	_, hasHour := fields["chromeScheduleHour"]
	_, hasPrune := fields["chromePruneOldImages"]
	isZeroUnconfiguredStruct := !hasConfigured && hasAuto && hasFreq && hasWeekday && hasHour && hasPrune &&
		!raw.Configured &&
		strings.TrimSpace(raw.ChromeScheduleFreq) == "" &&
		!raw.ChromeAutoUpdate &&
		!raw.ChromePruneOldImages &&
		raw.ChromeScheduleWeekday == 0 &&
		raw.ChromeScheduleHour == 0
	if (hasConfigured || hasAuto || hasFreq || hasWeekday || hasHour || hasPrune) && !isZeroUnconfiguredStruct {
		out.Configured = true
	}
	*u = out
	return nil
}

// ValidateUpdateSettings strictly validates an UpdateSettings payload.
func ValidateUpdateSettings(in UpdateSettings) (UpdateSettings, error) {
	if !in.Configured && in == (UpdateSettings{}) {
		return DefaultUpdateSettings(), nil
	}
	freq := strings.ToLower(strings.TrimSpace(in.ChromeScheduleFreq))
	if freq == "" {
		freq = UpdateFreqWeekly
	}
	if freq != UpdateFreqDaily && freq != UpdateFreqWeekly {
		return in, ErrInvalidUpdateFreq
	}
	if in.ChromeScheduleWeekday < 0 || in.ChromeScheduleWeekday > 6 {
		return in, ErrInvalidUpdateWeekday
	}
	if in.ChromeScheduleHour < 0 || in.ChromeScheduleHour > 23 {
		return in, ErrInvalidUpdateHour
	}
	return UpdateSettings{
		Configured:            true,
		ChromeAutoUpdate:      in.ChromeAutoUpdate,
		ChromeScheduleFreq:    freq,
		ChromeScheduleWeekday: in.ChromeScheduleWeekday,
		ChromeScheduleHour:    in.ChromeScheduleHour,
		ChromePruneOldImages:  in.ChromePruneOldImages,
	}, nil
}

// NormalizeUpdateSettings normalizes loaded UpdateSettings without failing on legacy/corrupted state.json fields.
func NormalizeUpdateSettings(in UpdateSettings) UpdateSettings {
	if !in.Configured && in == (UpdateSettings{}) {
		return DefaultUpdateSettings()
	}
	clean, err := ValidateUpdateSettings(in)
	if err != nil {
		def := DefaultUpdateSettings()
		def.ChromeAutoUpdate = in.ChromeAutoUpdate
		def.ChromePruneOldImages = in.ChromePruneOldImages
		if f := strings.ToLower(strings.TrimSpace(in.ChromeScheduleFreq)); f == UpdateFreqDaily || f == UpdateFreqWeekly {
			def.ChromeScheduleFreq = f
		}
		if in.ChromeScheduleWeekday >= 0 && in.ChromeScheduleWeekday <= 6 {
			def.ChromeScheduleWeekday = in.ChromeScheduleWeekday
		}
		if in.ChromeScheduleHour >= 0 && in.ChromeScheduleHour <= 23 {
			def.ChromeScheduleHour = in.ChromeScheduleHour
		}
		return def
	}
	return clean
}

var updateWeekdayZhNames = [7]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}

func formatUpdatesAuditSummary(u UpdateSettings) string {
	autoLabel := "已关闭"
	if u.ChromeAutoUpdate {
		if u.ChromeScheduleFreq == UpdateFreqDaily {
			autoLabel = fmt.Sprintf("每天%02d:00", u.ChromeScheduleHour)
		} else {
			wd := DefaultUpdateWeekday
			if u.ChromeScheduleWeekday >= 0 && u.ChromeScheduleWeekday < 7 {
				wd = u.ChromeScheduleWeekday
			}
			autoLabel = fmt.Sprintf("每周%s%02d:00", updateWeekdayZhNames[wd], u.ChromeScheduleHour)
		}
	}
	pruneLabel := "保留"
	if u.ChromePruneOldImages {
		pruneLabel = "自动清理"
	}
	return fmt.Sprintf("Chrome自动更新=%s(旧镜像:%s)", autoLabel, pruneLabel)
}
