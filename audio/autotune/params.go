// Package autotune accorde une voix en flux : la hauteur est suivie trame par
// trame (YIN), resserrée vers le centre de la voix, accrochée sans glissé à la
// note la plus proche d'une gamme, puis la voix y est portée période par
// période (TD-PSOLA). Un écho en peigne court, un passe-haut et un limiteur
// finissent le son, comme scripts/autotune.py de legumemusic dont c'est le
// portage temps réel.
package autotune

import (
	"fmt"
	"strconv"
	"strings"
)

// Params règle l'effet. Le zéro n'est pas un réglage utile : partir de Nova().
type Params struct {
	Enabled bool `json:"enabled"`
	// Flatten resserre l'intonation vers le centre de la voix : 0 la garde, 1
	// en fait une seule note.
	Flatten float64 `json:"flatten"`
	// Scale est la gamme : chromatic, minor ou penta.
	Scale string `json:"scale"`
	// Root est la première note de la gamme : median (la note centrale de la
	// voix), median-2 ou median+3 (décalée en demi-tons), ou un nom de note
	// comme A, C#, Eb.
	Root string `json:"root"`
	// Metal est le gain de l'écho en peigne (5 et 11 ms), 0 pour aucun.
	Metal float64 `json:"metal"`
	// Glide est la durée en secondes du passage d'une note à la suivante.
	Glide float64 `json:"glide"`
	// Hold est l'écart en demi-tons dont la voix doit s'éloigner de sa note
	// pour en changer.
	Hold float64 `json:"hold"`
}

// Nova rend les réglages de la voix de Nova dans legumemusic
// (scripts/nova_react.py, AUTOTUNE), effet actif, à un détail près : un
// glissé de 50 ms d'une note à l'autre, le défaut du script, là où Nova n'en
// a pas. Sans, les changements de note sonnaient trop francs à l'écoute.
func Nova() Params {
	return Params{Enabled: true, Flatten: 0.5, Scale: "minor", Root: "median", Metal: 0.12, Glide: 0.05, Hold: 1.0}
}

var scales = map[string][]int{
	"chromatic": {0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
	"minor":     {0, 2, 3, 5, 7, 8, 10},
	"penta":     {0, 3, 5, 7, 10},
}

// Scales liste les gammes connues.
func Scales() []string { return []string{"chromatic", "minor", "penta"} }

// Validate vérifie les bornes de chaque réglage.
func (p Params) Validate() error {
	if p.Flatten < 0 || p.Flatten > 1 {
		return fmt.Errorf("autotune: flatten %g hors de [0, 1]", p.Flatten)
	}
	if _, ok := scales[p.Scale]; !ok {
		return fmt.Errorf("autotune: gamme %q inconnue (%s)", p.Scale, strings.Join(Scales(), ", "))
	}
	if _, _, err := parseRoot(p.Root); err != nil {
		return err
	}
	if p.Metal < 0 || p.Metal > 1 {
		return fmt.Errorf("autotune: metal %g hors de [0, 1]", p.Metal)
	}
	if p.Glide < 0 || p.Glide > 1 {
		return fmt.Errorf("autotune: glide %g hors de [0, 1] s", p.Glide)
	}
	if p.Hold < 0 || p.Hold > 12 {
		return fmt.Errorf("autotune: hold %g hors de [0, 12] demi-tons", p.Hold)
	}
	return nil
}

var noteClasses = map[byte]int{'C': 0, 'D': 2, 'E': 4, 'F': 5, 'G': 7, 'A': 9, 'B': 11}

// parseRoot lit Root. median dit si la racine vient de la voix ; offset est
// alors le décalage en demi-tons, sinon la classe de hauteur fixée (C = 0).
func parseRoot(s string) (median bool, offset int, err error) {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, "median"); ok {
		if rest == "" {
			return true, 0, nil
		}
		n, err := strconv.Atoi(rest)
		if err != nil || (rest[0] != '+' && rest[0] != '-') || n < -12 || n > 12 {
			return false, 0, fmt.Errorf("autotune: racine %q : median, median-2, median+3…", s)
		}
		return true, n, nil
	}
	if s == "" {
		return false, 0, fmt.Errorf("autotune: racine vide")
	}
	pc, ok := noteClasses[strings.ToUpper(s[:1])[0]]
	if !ok {
		return false, 0, fmt.Errorf("autotune: racine %q : median ou un nom de note (A, C#, Eb)", s)
	}
	switch s[1:] {
	case "":
	case "#", "♯":
		pc++
	case "b", "♭":
		pc--
	default:
		return false, 0, fmt.Errorf("autotune: racine %q : median ou un nom de note (A, C#, Eb)", s)
	}
	return false, (pc + 12) % 12, nil
}
