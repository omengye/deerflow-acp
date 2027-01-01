package budget

import "unicode"

// EstimatedTextTokens is shared by both admission paths. Reported provider
// usage is authoritative at settlement. Count CJK runes separately.
func EstimatedTextTokens(text []byte) int64 {
	var ascii, other int64
	for _, r := range string(text) {
		if r < 128 {
			ascii++
		} else if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			other += 2
		} else {
			other++
		}
	}
	return (ascii+3)/4 + other
}
