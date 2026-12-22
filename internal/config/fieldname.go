package config

import (
	"slices"
	"strings"
	"unicode"
)

// fieldKey is the form in which a field name is compared with the misspellings
// of a field: lower case, without "_" and "-", without white space and
// without the characters that are not seen (control and format characters such
// as the zero-width space, the direction marks and the soft hyphen; combining
// marks; fillers), with full-width and mathematical letters as the plain
// letters and with the Cyrillic and Greek letters that look like Latin ones as
// those. It is what NFKC and a table of confusables would give for the names
// that matter here, without a new dependency; a name that is on neither is
// compared as it is.
//
// It is only used to recognise a misspelling of a field that protects the
// server, never to find a field: a name that is only close to a field is
// refused when it is on the fixed list of misspellings after this step, and
// otherwise it is as unknown as before.
func fieldKey(name string) string {
	var b strings.Builder
	for _, r := range name {
		if invisible(r) {
			continue
		}
		if r = foldLetter(r); r != '_' && r != '-' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// invisible reports whether r is white space or a character that is not seen
// in a name (so that "unlock " with a trailing space, or with a zero-width
// space inside, looks like "unlock").
func invisible(r rune) bool {
	switch r {
	case 0x115F, 0x1160, 0x2800, 0x3164, 0xFFA0: // fillers that are letters or symbols
		return true
	}
	return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Mn, unicode.Me, unicode.Co)
}

// foldLetter returns the plain, lower case letter (or "-" or "_") that r
// stands for, or its lower case form if it stands for none.
func foldLetter(r rune) rune {
	r = unicode.ToLower(r)
	switch {
	case r >= 0xFF01 && r <= 0xFF5E: // full-width ASCII
		r -= 0xFEE0
	case r >= 0x1D400 && r <= 0x1D6A3: // mathematical letters: 13 alphabets of A-Z and a-z
		if i := (r - 0x1D400) % 52; i < 26 {
			r = 'a' + i
		} else {
			r = 'a' + i - 26
		}
	case r >= 0x24D0 && r <= 0x24E9: // circled letters
		r = 'a' + r - 0x24D0
	case r >= 0x249C && r <= 0x24B5: // parenthesized letters
		r = 'a' + r - 0x249C
	default:
		if to, ok := lookalikes[r]; ok {
			r = to
		} else if to, ok := plainLetter[r]; ok {
			r = to
		}
	}
	return unicode.ToLower(r)
}

// lookalikes are the lower case letters that look like a Latin letter (and the
// dashes that look like "-"), mostly from a keyboard layout of another
// language.
var lookalikes = map[rune]rune{
	// Cyrillic.
	0x0430: 'a', 0x0441: 'c', 0x0435: 'e', 0x043E: 'o', 0x0440: 'p', 0x0445: 'x', 0x0443: 'y', 0x0456: 'i',
	0x0458: 'j', 0x0455: 's', 0x04BB: 'h', 0x0501: 'd', 0x051B: 'q', 0x051D: 'w', 0x043A: 'k', 0x04CF: 'l',
	// Greek.
	0x03BF: 'o', 0x03BD: 'v', 0x03B9: 'i', 0x03BA: 'k', 0x03C1: 'p', 0x03B1: 'a', 0x03C5: 'u', 0x03C7: 'x',
	// Latin letters and numerals that are not ASCII.
	0x0131: 'i', 0x017F: 's', 0x2113: 'l', 0x217C: 'l', 0x2170: 'i', 0x2174: 'v', 0x2179: 'x', 0x0269: 'i',
	0x0261: 'g', 0x01C0: 'l',
	// Hyphen, non-breaking hyphen, figure dash, en dash, minus.
	0x2010: '-', 0x2011: '-', 0x2012: '-', 0x2013: '-', 0x2212: '-',
}

// slips returns the spellings of word (lower case) with two neighbouring
// letters swapped, one letter missing or one letter doubled: the slips of a
// typist, such as "unlokc", "unlok" and "unlockk" for "unlock". It is not a
// distance: it has no threshold and it is applied to the name of a protecting
// field only, so it is a handful of words that are no field of any client,
// and what a future field is called does not matter to it.
func slips(word string) []string {
	letters := []rune(word)
	var out []string
	add := func(s []rune) {
		if w := string(s); w != word && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	for i := range letters {
		add(slices.Delete(slices.Clone(letters), i, i+1))
		add(slices.Insert(slices.Clone(letters), i, letters[i]))
		if i+1 < len(letters) {
			swapped := slices.Clone(letters)
			swapped[i], swapped[i+1] = swapped[i+1], swapped[i]
			add(swapped)
		}
	}
	return out
}

// isMisspelling reports whether key (as fieldKey makes it) is one of the
// listed misspellings or a slip of the name of the field, also when a digit or
// a capital I stands for a letter (confusable on both sides).
func isMisspelling(key string, typos []string, field string) bool {
	conf := confusable(key)
	for _, t := range typos {
		if confusable(t) == conf {
			return true
		}
	}
	for _, slip := range slips(confusable(fieldKey(field))) {
		if slip == conf {
			return true
		}
	}
	return false
}

// plainLetter is plainLetters the other way round: the letter that a rune of
// plainLetters stands for.
var plainLetter = func() map[rune]rune {
	m := make(map[rune]rune)
	for plain, runes := range plainLetters {
		for _, r := range runes {
			m[r] = plain
		}
	}
	return m
}()

// confusable is the form in which two names are compared when a digit or a
// capital I may have been put for a letter ("unl0ck", "unIock", "b0ts"): 0
// is o and 1 and i are l. It is applied to both sides of a comparison and to
// nothing else (fieldKey keeps the digits), so a name that matters has the
// same confusable form as every spelling of it that a reader takes for it.
func confusable(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '0':
			return 'o'
		case '1', 'i':
			return 'l'
		}
		return r
	}, s)
}

// plainLetters are the lower case letters, per plain letter, that are written like it with something added: accents, a stroke, or the small raised or lowered form of a modifier or sub-/superscript letter. It is what NFKD gives for them, without a new dependency (the marks of a decomposed letter are dropped by invisible).
var plainLetters = map[rune]string{
	'a': "ªàáâãäåāăąǎǟǡǻȁȃȧᴬᵃḁạảấầẩẫậắằẳẵặₐ",
	'b': "ᴮᵇḃḅḇ",
	'c': "çćĉċčᶜḉ",
	'd': "ďđᴰᵈḋḍḏḑḓⅆ",
	'e': "èéêëēĕėęěȅȇȩᴱᵉḕḗḙḛḝẹẻẽếềểễệₑℯⅇ",
	'f': "ᶠḟ",
	'g': "ĝğġģǧǵᴳᵍḡℊ",
	'h': "ĥħȟʰᴴḣḥḧḩḫẖₕℎ",
	'i': "ìíîïĩīĭįǐȉȋᴵᵢḭḯỉịⁱℹⅈ",
	'j': "ĵǰʲᴶⅉ",
	'k': "ķǩᴷᵏḱḳḵₖ",
	'l': "ĺļľłˡᴸḷḹḻḽₗℓ",
	'm': "ᴹᵐḿṁṃₘ",
	'n': "ñńņňǹᴺṅṇṉṋⁿₙ",
	'o': "ºòóôõöøōŏőơǒǫǭȍȏȫȭȯȱᴼᵒṍṏṑṓọỏốồổỗộớờởỡợₒℴ",
	'p': "ᴾᵖṕṗₚ",
	'r': "ŕŗřȑȓʳᴿᵣṙṛṝṟ",
	's': "śŝşšſșˢṡṣṥṧṩẛₛ",
	't': "ţťŧțᵀᵗṫṭṯṱẗₜ",
	'u': "ùúûüũūŭůűųưǔǖǘǚǜȕȗᵁᵘᵤṳṵṷṹṻụủứừửữự",
	'v': "ᵛᵥṽṿ",
	'w': "ŵʷᵂẁẃẅẇẉẘ",
	'x': "ˣẋẍₓ",
	'y': "ýÿŷȳʸẏẙỳỵỷỹ",
	'z': "źżžᶻẑẓẕ",
}
