package library

import (
	"regexp"
	"strings"
)

// Country codes are provider conventions embedded in titles, e.g.
// "4K-DE - Frisco King (2026) (US)". They are not a provider API
// field, so they are extracted from the title at import time and
// stored in items.country (migration 5). Filtering by country is
// then a plain SQL filter.
//
// Recognised forms:
//   - a trailing parenthesised two-letter uppercase code: "(US)", "(DE)"
//   - a leading quality tag followed by a two-letter code: "4K-DE", "FHD-US"
//   - a leading two-letter code followed by a separator: "DE - Title", "US: Title"
var (
	countryTrailing = regexp.MustCompile(`(?i)\(([a-z]{2})\)\s*$`)
	countryPrefix   = regexp.MustCompile(`(?i)^[a-z0-9]+[-_\s]+([a-z]{2})\b\s*[-:\]]`)
	countryBare     = regexp.MustCompile(`(?i)^([a-z]{2})[\s:]+`)
)

// countryFromTitle returns the uppercase two-letter country code in a
// title, or "" when there is none. A bare two-letter prefix is only
// accepted when it is followed by a separator and the remainder is
// not itself a year-like token, to avoid mistaking words such as
// "Up" for a code.
// knownCountries is the ISO 3166 alpha-2 set, so quality tags such
// as (HD) or words such as "Up" are never mistaken for a country.
var knownCountries = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`AD AE AF AG AI AL AM AO AQ AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BV BW BY BZ CA CC CD CF CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE JM JO JP KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT MU MV MW MX MY MZ NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT QA RE RO RS RU RW SA SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TD TF TG TH TJ TL TM TN TO TR TV TW TZ UA UG UM UN US UY UZ VA VC VE VG VI VN VU WF WS YE YT ZA ZM ZW`) {
		knownCountries[c] = true
	}
}

func countryFromTitle(title string) string {
	var m []string
	if m = countryTrailing.FindStringSubmatch(title); m != nil {
	} else if m = countryPrefix.FindStringSubmatch(title); m != nil {
	} else if m = countryBare.FindStringSubmatch(title); m != nil {
	} else {
		return ""
	}
	code := strings.ToUpper(m[1])
	if knownCountries[code] {
		return code
	}
	return ""
}

// CountryRow is one country code with the number of available items.
type CountryRow struct {
	Code  string
	Count int
}

// Countries returns the distinct country codes for available items
// of the given kind (or all kinds when kind is empty), ordered by
// code, each with its item count.
func (l *Library) Countries(kind string) ([]CountryRow, error) {
	if kind != "" && kind != "movie" && kind != "series" && kind != "episode" {
		return nil, ErrInvalidKind
	}
	rows, err := l.db.Query(`SELECT country, COUNT(*) FROM items
		WHERE country IS NOT NULL AND country != '' AND available=1
			AND (?='' OR kind=?)
		GROUP BY country ORDER BY country`, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CountryRow
	for rows.Next() {
		var c CountryRow
		if err := rows.Scan(&c.Code, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// backfillCountries fills items.country for rows imported before
// migration 5, using the same title parser as new imports.
func (l *Library) backfillCountries() {
	rows, err := l.db.Query(`SELECT id, title FROM items WHERE country IS NULL OR country=''`)
	if err != nil {
		return
	}
	type pending struct {
		id   int64
		code string
	}
	var pendingList []pending
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			rows.Close()
			return
		}
		if code := countryFromTitle(title); code != "" {
			pendingList = append(pendingList, pending{id, code})
		}
	}
	rows.Close()
	if len(pendingList) == 0 {
		return
	}
	unlock := l.db.WriteLock()
	defer unlock()
	for _, p := range pendingList {
		if _, err := l.db.Exec(`UPDATE items SET country=? WHERE id=?`, p.code, p.id); err != nil {
			break
		}
	}
}
