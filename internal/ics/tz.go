package ics

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the container image has no zoneinfo, and TZID resolution depends on it
)

// loadZone resolves a TZID to an IANA location. Outlook and Exchange feeds use
// Windows zone names, which are mapped through a table of common zones.
// The second result is false when the name is unknown.
func loadZone(tzid string) (*time.Location, bool) { //nolint:gocyclo // a flat lookup table, one case per zone
	tzid = strings.TrimSpace(tzid)
	if tzid == "" {
		return nil, false
	}

	if loc, err := time.LoadLocation(tzid); err == nil && tzid != "Local" {
		return loc, true
	}

	var iana string
	switch tzid {
	case "Dateline Standard Time":
		iana = "Etc/GMT+12"
	case "UTC-11":
		iana = "Etc/GMT+11"
	case "Hawaiian Standard Time":
		iana = "Pacific/Honolulu"
	case "Alaskan Standard Time":
		iana = "America/Anchorage"
	case "Pacific Standard Time":
		iana = "America/Los_Angeles"
	case "US Mountain Standard Time":
		iana = "America/Phoenix"
	case "Mountain Standard Time":
		iana = "America/Denver"
	case "Central America Standard Time":
		iana = "America/Guatemala"
	case "Central Standard Time":
		iana = "America/Chicago"
	case "Canada Central Standard Time":
		iana = "America/Regina"
	case "Central Standard Time (Mexico)":
		iana = "America/Mexico_City"
	case "SA Pacific Standard Time":
		iana = "America/Bogota"
	case "Eastern Standard Time":
		iana = "America/New_York"
	case "US Eastern Standard Time":
		iana = "America/Indiana/Indianapolis"
	case "Atlantic Standard Time":
		iana = "America/Halifax"
	case "SA Western Standard Time":
		iana = "America/La_Paz"
	case "Newfoundland Standard Time":
		iana = "America/St_Johns"
	case "E. South America Standard Time":
		iana = "America/Sao_Paulo"
	case "Argentina Standard Time":
		iana = "America/Buenos_Aires"
	case "UTC", "Coordinated Universal Time":
		iana = "UTC"
	case "GMT Standard Time":
		iana = "Europe/London"
	case "Greenwich Standard Time":
		iana = "Atlantic/Reykjavik"
	case "W. Europe Standard Time":
		iana = "Europe/Berlin"
	case "Central Europe Standard Time":
		iana = "Europe/Budapest"
	case "Romance Standard Time":
		iana = "Europe/Paris"
	case "Central European Standard Time":
		iana = "Europe/Warsaw"
	case "W. Central Africa Standard Time":
		iana = "Africa/Lagos"
	case "GTB Standard Time":
		iana = "Europe/Bucharest"
	case "E. Europe Standard Time":
		iana = "Europe/Chisinau"
	case "FLE Standard Time":
		iana = "Europe/Kiev"
	case "Israel Standard Time":
		iana = "Asia/Jerusalem"
	case "South Africa Standard Time":
		iana = "Africa/Johannesburg"
	case "Egypt Standard Time":
		iana = "Africa/Cairo"
	case "Turkey Standard Time":
		iana = "Europe/Istanbul"
	case "Russian Standard Time":
		iana = "Europe/Moscow"
	case "Arab Standard Time":
		iana = "Asia/Riyadh"
	case "Iran Standard Time":
		iana = "Asia/Tehran"
	case "Arabian Standard Time":
		iana = "Asia/Dubai"
	case "Pakistan Standard Time":
		iana = "Asia/Karachi"
	case "India Standard Time":
		iana = "Asia/Kolkata"
	case "Nepal Standard Time":
		iana = "Asia/Kathmandu"
	case "Central Asia Standard Time":
		iana = "Asia/Bishkek"
	case "West Asia Standard Time":
		iana = "Asia/Tashkent"
	case "Ekaterinburg Standard Time":
		iana = "Asia/Yekaterinburg"
	case "SE Asia Standard Time":
		iana = "Asia/Bangkok"
	case "China Standard Time":
		iana = "Asia/Shanghai"
	case "Singapore Standard Time":
		iana = "Asia/Singapore"
	case "Taipei Standard Time":
		iana = "Asia/Taipei"
	case "Tokyo Standard Time":
		iana = "Asia/Tokyo"
	case "Korea Standard Time":
		iana = "Asia/Seoul"
	case "AUS Central Standard Time":
		iana = "Australia/Darwin"
	case "AUS Eastern Standard Time":
		iana = "Australia/Sydney"
	case "E. Australia Standard Time":
		iana = "Australia/Brisbane"
	case "Tasmania Standard Time":
		iana = "Australia/Hobart"
	case "New Zealand Standard Time":
		iana = "Pacific/Auckland"
	default:
		return nil, false
	}

	loc, err := time.LoadLocation(iana)
	if err != nil {
		return nil, false
	}
	return loc, true
}

// parseUTCOffset parses a TZOFFSETTO value such as "+0100" or "-053000"
// into seconds east of UTC.
func parseUTCOffset(s string) (int, error) {
	if len(s) != 5 && len(s) != 7 {
		return 0, fmt.Errorf("bad utc offset %q", s)
	}

	sign := 1
	switch s[0] {
	case '+':
	case '-':
		sign = -1
	default:
		return 0, fmt.Errorf("bad utc offset sign %q", s)
	}

	secs := 0
	for i, mul := range []int{3600, 60, 1} {
		lo := 1 + 2*i
		if lo >= len(s) {
			break
		}
		n, err := strconv.Atoi(s[lo : lo+2])
		if err != nil {
			return 0, fmt.Errorf("parse utc offset %q: %w", s, err)
		}
		secs += n * mul
	}
	return sign * secs, nil
}
