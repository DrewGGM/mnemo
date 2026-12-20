package extract

import "strings"

// unaccent maps the accented and ligature Latin letters of the languages of
// Western Europe to their base letters, as PostgreSQL's unaccent does for
// them; the input is already lower case. Decomposed accents are combining
// marks, which NormalizeName drops after this.
var unaccent = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a",
	"é", "e", "è", "e", "ê", "e", "ë", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i",
	"ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o", "ø", "o",
	"ú", "u", "ù", "u", "û", "u", "ü", "u",
	"ñ", "n", "ç", "c", "ý", "y", "ÿ", "y", "ł", "l",
	"ß", "ss", "æ", "ae", "œ", "oe",
)

// articles are the leading words NormalizeName drops, in Spanish and
// English, the languages of the benchmarks and of the first users.
var articles = map[string]bool{
	"el": true, "la": true, "los": true, "las": true, "lo": true,
	"un": true, "una": true, "unos": true, "unas": true,
	"the": true, "a": true, "an": true,
}

// dropMarks removes the combining diacritical marks (U+0300 to U+036F) that
// a decomposed accent, or the lower case of "İ", leaves after its letter.
// Other marks stay: in Thai, Devanagari or Hebrew they are vowels.
func dropMarks(r rune) rune {
	if r >= 0x300 && r <= 0x36f {
		return -1
	}
	return r
}

// NormalizeName is the form under which two mentions of an entity are the
// same name (docs/architecture.md §9): lower case, without accents, without
// a leading article and with single spaces. A name that is only an article
// keeps it.
func NormalizeName(s string) string {
	words := strings.Fields(strings.Map(dropMarks, unaccent.Replace(strings.ToLower(s))))
	if len(words) > 1 && articles[words[0]] {
		words = words[1:]
	}
	return strings.Join(words, " ")
}
