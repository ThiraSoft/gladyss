package autotune

import (
	"encoding/json"
	"math"
	"math/rand"
	"testing"
)

const sr = 24000

// voice fabrique une voix synthétique : trois harmoniques à la fréquence f(t).
func voice(seconds float64, f func(t float64) float64) []float32 {
	out := make([]float32, int(seconds*sr))
	phase := 0.0
	for i := range out {
		phase += 2 * math.Pi * f(float64(i)/sr) / sr
		out[i] = float32(0.25*math.Sin(phase) + 0.1*math.Sin(2*phase) + 0.05*math.Sin(3*phase))
	}
	return out
}

// track suit la hauteur d'un signal entier, par le YIN du Tuner.
func track(x []float32) []float64 {
	t, _ := New(sr, Nova())
	t.x, t.n, t.eof = x, len(x), true
	t.total = (t.n + t.hop - 1) / t.hop
	t.analyse()
	return t.raw
}

func runAll(t *testing.T, p Params, x []float32, block func() int) []float32 {
	t.Helper()
	tu, err := New(sr, p)
	if err != nil {
		t.Fatal(err)
	}
	var out []float32
	for i := 0; i < len(x); {
		n := min(block(), len(x)-i)
		out = append(out, tu.Process(x[i:i+n])...)
		i += n
	}
	return append(out, tu.Flush()...)
}

func whole(n int) func() int { return func() int { return n } }

func midiOf(hz float64) float64 { return 69 + 12*math.Log2(hz/440) }
func hzOf(m float64) float64    { return 440 * math.Pow(2, (m-69)/12) }

// Un sinus qui glisse de G3 à C4 doit sortir en marches sur les notes de la
// gamme de la mineur, sans glissé entre elles.
func TestGlideLandsOnScale(t *testing.T) {
	x := voice(3, func(s float64) float64 { return hzOf(55 + 5*s/3) })
	p := Params{Enabled: true, Flatten: 0, Scale: "minor", Root: "A", Glide: 0, Hold: 0.5}
	out := runAll(t, p, x, whole(1920))
	if len(out) != len(x) {
		t.Fatalf("longueur %d, attendu %d", len(out), len(x))
	}
	inScale := map[int]bool{9: true, 11: true, 0: true, 2: true, 4: true, 5: true, 7: true}
	pitch := track(out)
	var off, voiced int
	notes := map[int]bool{}
	prev := 0
	for i := 30; i < len(pitch)-20; i++ {
		m := pitch[i]
		if math.IsNaN(m) {
			continue
		}
		voiced++
		n := int(math.Round(m))
		if math.Abs(m-float64(n)) > 0.2 || !inScale[n%12] {
			off++
			continue
		}
		if n < prev {
			t.Errorf("trame %d : la note redescend de %d à %d", i, prev, n)
		}
		prev = n
		notes[n] = true
	}
	if voiced < 200 {
		t.Fatalf("%d trames voisées seulement", voiced)
	}
	if off > voiced/20 {
		t.Errorf("%d trames sur %d hors des notes de la gamme", off, voiced)
	}
	for _, n := range []int{55, 57, 59, 60} {
		if !notes[n] {
			t.Errorf("note %d jamais tenue (%v)", n, notes)
		}
	}
}

// Flatten à 1 réduit une voix qui ondule à une seule note.
func TestFlattenOneHoldsOneNote(t *testing.T) {
	x := voice(2.5, func(s float64) float64 { return hzOf(62 + 1.5*math.Sin(2*math.Pi*1.3*s)) })
	p := Nova()
	p.Flatten, p.Metal = 1, 0
	pitch := track(runAll(t, p, x, whole(480)))
	notes := map[int]int{}
	for i := 30; i < len(pitch)-20; i++ {
		if !math.IsNaN(pitch[i]) {
			notes[int(math.Round(pitch[i]))]++
		}
	}
	if len(notes) != 1 {
		t.Errorf("plusieurs notes : %v", notes)
	}
}

// Le découpage en blocs ne change rien à la sortie.
func TestBlocksDoNotMatter(t *testing.T) {
	x := voice(2, func(s float64) float64 { return 180 + 60*s })
	one := runAll(t, Nova(), x, whole(len(x)))
	rng := rand.New(rand.NewSource(1))
	for _, b := range []func() int{whole(1), whole(240), whole(1920), func() int { return 1 + rng.Intn(3000) }} {
		got := runAll(t, Nova(), x, b)
		if len(got) != len(one) {
			t.Fatalf("longueur %d au lieu de %d", len(got), len(one))
		}
		for i := range got {
			if got[i] != one[i] {
				t.Fatalf("échantillon %d : %g au lieu de %g", i, got[i], one[i])
			}
		}
	}
}

func TestSilenceStaysSilent(t *testing.T) {
	x := make([]float32, sr)
	out := runAll(t, Nova(), x, whole(1000))
	if len(out) != len(x) {
		t.Fatalf("longueur %d", len(out))
	}
	for i, v := range out {
		if v != 0 {
			t.Fatalf("échantillon %d : %g", i, v)
		}
	}
}

// Sans voix, PSOLA recopie l'entrée : seuls le passe-haut et le limiteur la
// touchent.
func TestUnvoicedPassesThrough(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	x := make([]float32, sr)
	for i := range x {
		x[i] = float32(rng.NormFloat64() * 0.05)
	}
	p := Nova()
	p.Metal = 0
	tu, _ := New(sr, p)
	got := append(tu.Process(x), tu.Flush()...)
	ref := newPost(sr, 0)
	want := append(ref.process(x), ref.flush()...)
	for i := range want {
		if math.Abs(float64(got[i]-want[i])) > 1e-5 {
			t.Fatalf("échantillon %d : %g au lieu de %g", i, got[i], want[i])
		}
	}
}

// Une fois le centre de la voix trouvé, la sortie suit l'entrée à moins de
// Latency().
func TestLatencyIsBounded(t *testing.T) {
	x := voice(3, func(s float64) float64 { return 200 + 30*math.Sin(3*s) })
	tu, _ := New(sr, Nova())
	lat := tu.latencySamples()
	if d := tu.Latency(); d.Milliseconds() > 120 {
		t.Errorf("latence annoncée %v", d)
	}
	in, out := 0, 0
	for in < len(x) {
		out += len(tu.Process(x[in : in+240]))
		in += 240
		if in > sr && in-out > lat {
			t.Fatalf("à %d échantillons d'entrée, %d de sortie : retard %d > %d", in, out, in-out, lat)
		}
	}
	t.Logf("latence %v (%d échantillons)", tu.Latency(), lat)
}

// Au démarrage, la sortie attend au plus 0,6 s de voix.
func TestWarmUpWaitsForVoice(t *testing.T) {
	x := voice(2, func(float64) float64 { return 220 })
	tu, _ := New(sr, Nova())
	out := 0
	for in := 0; in < len(x); in += 240 {
		out += len(tu.Process(x[in : in+240]))
		if out > 0 {
			if wait := float64(in+240) / sr; wait > 0.75 {
				t.Fatalf("premier son après %.2f s d'entrée", wait)
			}
			return
		}
	}
	t.Fatal("rien en sortie")
}

func TestRootParsing(t *testing.T) {
	for s, want := range map[string]int{"A": 9, "C#": 1, "Eb": 3, "B": 11, "Cb": 11} {
		med, pc, err := parseRoot(s)
		if err != nil || med || pc != want {
			t.Errorf("%q : %v %d %v", s, med, pc, err)
		}
	}
	for s, want := range map[string]int{"median": 0, "median-2": -2, "median+3": 3} {
		med, off, err := parseRoot(s)
		if err != nil || !med || off != want {
			t.Errorf("%q : %v %d %v", s, med, off, err)
		}
	}
	for _, s := range []string{"", "H", "median2", "A#b", "median-20"} {
		if _, _, err := parseRoot(s); err == nil {
			t.Errorf("%q accepté", s)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := Nova().Validate(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []Params{
		{Flatten: 2, Scale: "minor", Root: "median"},
		{Scale: "dorian", Root: "median"},
		{Scale: "minor", Root: "median", Metal: -1},
		{Scale: "minor", Root: "median", Glide: 3},
		{Scale: "minor", Root: "median", Hold: 20},
	} {
		if p.Validate() == nil {
			t.Errorf("%+v accepté", p)
		}
	}
}

func TestSnap(t *testing.T) {
	tu, _ := New(sr, Params{Scale: "minor", Root: "A"})
	tu.root = 9
	for in, want := range map[float64]float64{57: 57, 57.9: 57, 58.1: 59, 60.4: 60, 61.4: 62, 60.9: 60, 62.4: 62, 68.6: 69} {
		if got := tu.snap(in); got != want {
			t.Errorf("snap(%g) = %g, attendu %g", in, got, want)
		}
	}

}

func TestOverride(t *testing.T) {
	base := Nova()
	base.Enabled = false
	cases := map[string]Params{
		`true`:                              func() Params { p := base; p.Enabled = true; return p }(),
		`false`:                             base,
		`{"flatten":0.2}`:                   func() Params { p := base; p.Enabled, p.Flatten = true, 0.2; return p }(),
		`{"enabled":false,"scale":"penta"}`: func() Params { p := base; p.Scale = "penta"; return p }(),
	}
	for in, want := range cases {
		var o Override
		if err := json.Unmarshal([]byte(in), &o); err != nil {
			t.Fatalf("%s : %v", in, err)
		}
		if got := o.Apply(base); got != want {
			t.Errorf("%s : %+v, attendu %+v", in, got, want)
		}
	}
	var o Override
	if json.Unmarshal([]byte(`{"flaten":1}`), &o) == nil {
		t.Error("champ inconnu accepté")
	}
}

// Deux secondes de silence avant la voix : le centre est pris sur la voix, et
// le silence sort sans attendre la fin de l'attente.
func TestSilenceBeforeVoice(t *testing.T) {
	x := append(make([]float32, 2*sr), voice(2, func(float64) float64 { return 220 })...)
	p := Nova()
	tu, _ := New(sr, p)
	out := 0
	for in := 0; in < len(x); in += 240 {
		out += len(tu.Process(x[in : in+240]))
		if in == sr && out < sr/2 {
			t.Errorf("après 1 s de silence, %d échantillons sortis", out)
		}
	}
	tu.Flush()
	c, _, ok := tu.Centre()
	if want := midiOf(220); !ok || math.Abs(c-want) > 0.3 {
		t.Errorf("centre %.2f, attendu %.2f", c, want)
	}
}
