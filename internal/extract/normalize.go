package extract

import "strings"

// unaccent maps the accented Latin letters of Spanish, Portuguese, French
// and German to their base letter, as PostgreSQL's unaccent does; the input
// is already lower case.
var unaccent = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a",
	"é", "e", "è", "e", "ê", "e", "ë", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i",
	"ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o",
	"ú", "u", "ù", "u", "û", "u", "ü", "u",
	"ñ", "n", "ç", "c", "ý", "y", "ÿ", "y",
)

// articles are the leading words NormalizeName drops, in Spanish and
// English, the languages of the benchmarks and of the first users.
var articles = map[string]bool{
	"el": true, "la": true, "los": true, "las": true, "lo": true,
	"un": true, "una": true, "unos": true, "unas": true,
	"the": true, "a": true, "an": true,
}

// NormalizeName is the form under which two mentions of an entity are the
// same name (docs/architecture.md §9): lower case, without accents, without
// a leading article and with single spaces. A name that is only an article
// keeps it.
func NormalizeName(s string) string {
	words := strings.Fields(unaccent.Replace(strings.ToLower(s)))
	if len(words) > 1 && articles[words[0]] {
		words = words[1:]
	}
	return strings.Join(words, " ")
}
