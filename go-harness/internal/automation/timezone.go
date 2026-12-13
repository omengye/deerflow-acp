package automation

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// FallbackTimezone is used only when the host zone cannot be resolved to an
// IANA name (for example on Windows without DEERFLOW_TIMEZONE).
const FallbackTimezone = "Asia/Shanghai"

var (
	defaultZoneOnce sync.Once
	defaultZone     string
)

// DefaultTimezone resolves the IANA zone applied to schedules that omit one.
// Order: DEERFLOW_TIMEZONE, TZ, the /etc/localtime link, then FallbackTimezone.
// The value is resolved once per process so a schedule never changes meaning
// between creation and a later reschedule in the same daemon.
func DefaultTimezone() string {
	defaultZoneOnce.Do(func() { defaultZone = resolveTimezone(os.Getenv, os.Readlink) })
	return defaultZone
}

func resolveTimezone(getenv func(string) string, readlink func(string) (string, error)) string {
	for _, key := range []string{"DEERFLOW_TIMEZONE", "TZ"} {
		if zone := strings.TrimPrefix(strings.TrimSpace(getenv(key)), ":"); validZone(zone) {
			return zone
		}
	}
	if target, err := readlink("/etc/localtime"); err == nil {
		target = filepath.ToSlash(target)
		if i := strings.LastIndex(target, "zoneinfo/"); i >= 0 {
			if zone := target[i+len("zoneinfo/"):]; validZone(zone) {
				return zone
			}
		}
	}
	return FallbackTimezone
}

func validZone(zone string) bool {
	if zone == "" || zone == "Local" || strings.HasPrefix(zone, "/") {
		return false
	}
	_, err := time.LoadLocation(zone)
	return err == nil
}
