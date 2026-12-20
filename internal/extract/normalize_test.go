package extract

import "testing"

func TestNormalizeName(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"leading article and capitals", "La Universidad EAFIT", "universidad eafit"},
		{"already normal", "universidad eafit", "universidad eafit"},
		{"accents", "Medellín, Bogotá y São Paulo", "medellin, bogota y sao paulo"},
		{"capital accents", "ÁLVARO ÚRSULA", "alvaro ursula"},
		{"enye", "La Niña", "nina"},
		{"decomposed accent", "Mari\u0301a", "maria"},
		{"dotted capital i", "İstanbul", "istanbul"},
		{"other marks stay", "\u0e44\u0e01\u0e48 \u263a\ufe0f", "\u0e44\u0e01\u0e48 \u263a\ufe0f"},
		{"ligatures and stroked letters", "Straße Æsir Øresund Łukasz", "strasse aesir oresund lukasz"},
		{"repeated spaces", "  Juan   Pablo \t Gómez  ", "juan pablo gomez"},
		{"english article", "The Office", "office"},
		{"only the first article", "Los Las Vegas", "las vegas"},
		{"article inside the name", "Casa de la Moneda", "casa de la moneda"},
		{"only an article", "La", "la"},
		{"article prefix of a word", "Laura", "laura"},
		{"empty", "   ", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NormalizeName(c.in); got != c.want {
				t.Errorf("NormalizeName(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}
