package library

import (
	"strings"
	"unicode"
)

// normalizeSearch produces the value stored in items.search_title:
// lowercase, accents folded to ASCII and runs of whitespace collapsed
// to single spaces (spec section 5).
func normalizeSearch(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r >= unicode.MaxASCII {
			if folded, ok := foldAccent(r); ok {
				for _, fr := range folded {
					b.WriteRune(unicode.ToLower(fr))
				}
				prevSpace = false
				continue
			}
			// Unknown non-ASCII: keep the rune, lowercased.
			r = unicode.ToLower(r)
		}
		if unicode.IsSpace(r) {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.TrimRight(b.String(), " ")
}

// normalizeSort produces the value stored in items.sort_title:
// normalizeSearch plus a leading "The", "A" or "An" removed, so titles
// sort without their article (spec section 5).
func normalizeSort(s string) string {
	t := normalizeSearch(s)
	lower := strings.ToLower(t)
	for _, article := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(lower, article) && len(t) > len(article) {
			return t[len(article):]
		}
	}
	return t
}

// foldAccent maps accented Latin runes to their ASCII base. It covers
// Latin-1 Supplement and Latin Extended-A plus the common combining
// marks, which is enough for provider titles without adding a
// dependency (spec section 3 allows only modernc.org/sqlite).
func foldAccent(r rune) (string, bool) {
	if r >= 0x0300 && r <= 0x036F {
		return "", true // combining marks: drop
	}
	if s, ok := accentMap[r]; ok {
		return s, true
	}
	return "", false
}

var accentMap = map[rune]string{
	'À': "A", 'Á': "A", 'Â': "A", 'Ã': "A", 'Ä': "A", 'Å': "A", 'Ā': "A", 'Ă': "A", 'Ą': "A",
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'ā': "a", 'ă': "a", 'ą': "a",
	'Æ': "AE", 'æ': "ae",
	'Ç': "C", 'ç': "c", 'Ć': "C", 'ć': "c", 'Ĉ': "C", 'ĉ': "c", 'Ċ': "C", 'ċ': "c", 'Č': "C", 'č': "c",
	'Ð': "D", 'ð': "d", 'Ď': "D", 'ď': "d",
	'È': "E", 'É': "E", 'Ê': "E", 'Ë': "E", 'Ē': "E", 'ē': "e", 'Ĕ': "e", 'ĕ': "e", 'Ė': "E", 'ė': "e",
	'è': "e", 'é': "e", 'ê': "e", 'ë': "e", 'ę': "e", 'Ę': "E", 'ÿ': "y",
	'Ě': "E", 'ě': "e", 'Ĝ': "G", 'ĝ': "g", 'Ğ': "G", 'ğ': "g", 'Ġ': "G", 'ġ': "g", 'Ģ': "G", 'ģ': "g",
	'Ì': "I", 'Í': "I", 'Î': "I", 'Ï': "I", 'Ĩ': "I", 'ĩ': "i", 'Ī': "I", 'ī': "i", 'Ĭ': "I", 'ĭ': "i",
	'ì': "i", 'í': "i", 'î': "i", 'ï': "i", 'Į': "I", 'į': "i", 'İ': "I", 'ı': "i",
	'Ĵ': "J", 'ĵ': "j", 'Ķ': "K", 'ķ': "k", 'Ł': "L", 'ł': "l", 'Ĺ': "L", 'ĺ': "l", 'Ļ': "L", 'ļ': "l",
	'Ľ': "L", 'ľ': "l", 'Ŀ': "L",
	'Ñ': "N", 'ñ': "n", 'Ń': "N", 'ń': "n", 'Ņ': "N", 'ņ': "n", 'Ň': "N", 'ň': "n",
	'Ò': "O", 'Ó': "O", 'Ô': "O", 'Õ': "O", 'Ö': "O", 'Ø': "O", 'ø': "o",
	'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o", 'ō': "o", 'Ō': "O", 'ŏ': "o", 'Ő': "O", 'ő': "o",
	'Œ': "OE", 'œ': "oe",
	'Ù': "U", 'Ú': "U", 'Û': "U", 'Ü': "U", 'Ũ': "U", 'ũ': "u", 'Ū': "U", 'ū': "u", 'Ŭ': "U", 'ŭ': "u",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ů': "u", 'Ů': "U", 'Ű': "U", 'ű': "u", 'ų': "u",
	'Ų': "U",
	'Ý': "Y", 'ý': "y", 'Ŷ': "Y", 'ŷ': "y", 'Ÿ': "Y",
	'Ś': "S", 'ś': "s", 'Ŝ': "S", 'ŝ': "s", 'Ş': "S", 'ş': "s", 'Š': "S", 'š': "s",
	'Ţ': "T", 'ţ': "t", 'Ť': "T", 'ť': "t", 'Ŵ': "W", 'ŵ': "w",
	'Ź': "Z", 'ź': "z", 'Ż': "Z", 'ż': "z", 'Ž': "Z", 'ž': "z",
}
