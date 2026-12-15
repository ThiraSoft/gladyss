package autotune

import (
	"fmt"
	"math"
	"slices"
	"time"
)

// Analyse : une trame toutes les 10 ms, entre 110 et 700 Hz, comme le pyin de
// la référence Python.
const (
	hopSeconds = 0.01
	fMin       = 110.0
	fMax       = 700.0
	// maxShift borne le décalage : au-delà, c'est une erreur de suivi, pas une note.
	maxShift = 4.0
	// Une trame à plus de octaveTol demi-tons de la médiane de ses voisines
	// (medRadius de chaque côté) est un saut d'octave du suivi : elle est
	// tenue pour non voisée.
	octaveTol = 2.5
	medRadius = 3
	// YIN : fenêtre d'intégration, seuil de la différence normalisée, et
	// silence en dessous duquel on ne cherche pas de hauteur (-50 dBFS).
	yinWindowSeconds = 0.025
	yinThreshold     = 0.3
	silenceRMS       = 0.003
	// Une trame forte (loudRMS, -34 dBFS) sans creux sous le seuil garde
	// son minimum s'il passe sous yinFallback. Réglés sur la voix de Pocket
	// TTS contre le pyin de la référence.
	loudRMS     = 0.02
	yinFallback = 0.6
	// Le centre de la voix (donc la racine « median ») est pris, puis figé, sur ses
	// warmVoiced premières trames voisées (0,6 s), ou sur ce qu'il y a après
	// warmMaxSeconds d'audio si la voix tarde.
	// 0,3 s laissait la racine à trois demi-tons de celle de la phrase entière
	// sur un « Bonjour » plus haut que le reste ; 0,6 s la ramène à un.
	warmVoiced     = 60
	warmMaxSeconds = 1.5
	// Limiteur : plafond, demi-attaque et relâchement, ceux d'alimiter.
	limitLevel     = 0.95
	limitAttack    = 0.0025
	limitRelease   = 0.05
	highpassHz     = 90.0
	combFirstMs    = 5
	combSecondMs   = 11
	combSecondGain = 0.6
)

type mark struct {
	t, period int
	voiced    bool
}

// Tuner accorde un énoncé. Il garde l'état d'une phrase : un énoncé, un
// Tuner. Il n'est pas sûr pour un usage concurrent.
//
// Latence : en régime établi, la sortie a au plus Latency() de retard sur
// l'entrée (environ 90 ms à 24 kHz). Elle vient de la demi-fenêtre de YIN, des
// trois trames d'avance du filtre d'octave, de deux à trois périodes pour poser
// les grains de PSOLA et de l'anticipation du limiteur. Au début de chaque
// énoncé s'y ajoute l'attente du centre de la voix : au plus 0,6 s de voix ou
// 1,5 s d'audio après la première trame voisée, rendus d'un coup ensuite. Le
// silence qui précède passe sans attendre.
type Tuner struct {
	sr         int
	p          Params
	scale      []int
	rootMedian bool
	rootOffset int

	hop, span, wint, tauMin, tauMax, bigP int

	// Entrée en indices absolus : x[i-xBase] est l'échantillon i.
	x     []float32
	xBase int
	n     int
	eof   bool
	total int // nombre de trames, connu à la fin seulement

	raw  []float64 // hauteur MIDI par trame, NaN si non voisée
	filt []float64 // après rejet des sauts d'octave

	warm       bool
	warmEnd    int
	warmVoiced int
	warmFirst  int
	rooted     bool
	root       int
	// centre est la médiane des hauteurs voisées du début de l'énoncé, figée
	// ensuite avec la racine : une racine fixe et un centre qui dériverait
	// finiraient par tomber entre deux notes de la gamme.
	centre float64

	ratio  []float64 // fréquence cible / fréquence source, par trame accordée
	f0     []float64 // fréquence source, NaN si non voisée
	steps  float64
	held   float64
	cur    float64
	step   float64
	hasHel bool
	hasCur bool
	last   float64

	marks     []mark
	nextMark  int
	marksDone bool

	ts        float64
	k         int // dernière marque à t <= ts, -1 avant la première
	synthDone bool
	acc, norm []float64
	accBase   int // acc[i-accBase] est l'échantillon de sortie i
	emitted   int

	hann map[int][]float64
	post *post
	yinB []float64
	yinD []float64
}

// New prépare un Tuner pour de l'audio mono à sampleRate.
func New(sampleRate int, p Params) (*Tuner, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if sampleRate < 8000 {
		return nil, fmt.Errorf("autotune: taux %d Hz trop bas", sampleRate)
	}
	median, offset, _ := parseRoot(p.Root)
	t := &Tuner{
		sr: sampleRate, p: p, scale: scales[p.Scale],
		rootMedian: median, rootOffset: offset,
		hop:    int(math.Round(hopSeconds * float64(sampleRate))),
		wint:   int(math.Round(yinWindowSeconds * float64(sampleRate))),
		tauMin: int(float64(sampleRate) / fMax),
		tauMax: int(math.Ceil(float64(sampleRate) / fMin)),
		total:  -1,
		k:      -1,
		hann:   map[int][]float64{},
		post:   newPost(sampleRate, p.Metal),
	}
	t.span = t.wint + t.tauMax + 1
	t.bigP = max(int(float64(sampleRate)/fMin), t.hop) + 1
	t.steps = max(1, math.RoundToEven(p.Glide/hopSeconds))
	return t, nil
}

// Latency borne le retard de la sortie sur l'entrée une fois le centre de la
// voix trouvé.
func (t *Tuner) Latency() time.Duration {
	return time.Duration(float64(t.latencySamples()) / float64(t.sr) * float64(time.Second))
}

func (t *Tuner) latencySamples() int {
	return 4*t.bigP + (medRadius+2)*t.hop + t.span/2 + t.post.delay()
}

// Centre rend le centre de la voix (hauteur MIDI) et la racine de la gamme
// (classe de hauteur, C = 0), une fois fixés.
func (t *Tuner) Centre() (centre float64, root int, ok bool) {
	return t.centre, t.root, t.rooted
}

// Process prend la suite de l'énoncé et rend ce qui est prêt à jouer.
func (t *Tuner) Process(in []float32) []float32 {
	if t.eof {
		panic("autotune: Process après Flush")
	}
	t.x = append(t.x, in...)
	t.n += len(in)
	return t.run()
}

// Flush termine l'énoncé et rend le reste. La sortie totale a exactement la
// longueur de l'entrée.
func (t *Tuner) Flush() []float32 {
	t.eof = true
	t.total = (t.n + t.hop - 1) / t.hop
	out := t.run()
	return append(out, t.post.flush()...)
}

func (t *Tuner) run() []float32 {
	t.analyse()
	t.filter()
	t.warmUp()
	t.tune()
	t.placeMarks()
	ready := t.synthesise()
	out := t.emit(ready)
	t.trim()
	return out
}

func (t *Tuner) sample(i int) float32 {
	if i < 0 || i >= t.n {
		return 0
	}
	return t.x[i-t.xBase]
}

func (t *Tuner) frameOf(s int) int {
	fr := (s + t.hop/2) / t.hop
	if t.total >= 0 && fr >= t.total {
		fr = t.total - 1
	}
	return fr
}

// analyse suit la hauteur des trames dont la fenêtre est entière.
func (t *Tuner) analyse() {
	for {
		i := len(t.raw)
		c := i * t.hop
		if t.eof {
			if i >= t.total {
				return
			}
		} else if c-t.span/2+t.span > t.n {
			return
		}
		t.raw = append(t.raw, t.yin(c))
	}
}

// yin rend la hauteur MIDI autour de l'échantillon c, NaN si non voisée.
func (t *Tuner) yin(c int) float64 {
	if t.yinB == nil {
		t.yinB = make([]float64, t.span)
		t.yinD = make([]float64, t.tauMax+2)
	}
	b, d := t.yinB, t.yinD
	start := c - t.span/2
	var energy float64
	for j := range b {
		v := float64(t.sample(start + j))
		b[j] = v
		energy += v * v
	}
	if math.Sqrt(energy/float64(len(b))) < silenceRMS {
		return math.NaN()
	}
	// Différence, puis différence normalisée par sa moyenne cumulée.
	d[0] = 1
	var cum float64
	for tau := 1; tau <= t.tauMax; tau++ {
		var s float64
		for j := 0; j < t.wint; j++ {
			e := b[j] - b[j+tau]
			s += e * e
		}
		cum += s
		if cum == 0 {
			d[tau] = 1
		} else {
			d[tau] = s * float64(tau) / cum
		}
	}
	tau := -1
	for k := max(t.tauMin, 2); k < t.tauMax; k++ {
		if d[k] < yinThreshold {
			for k+1 < t.tauMax && d[k+1] < d[k] {
				k++
			}
			tau = k
			break
		}
	}
	if tau < 0 && math.Sqrt(energy/float64(len(b))) >= loudRMS {
		// Sans creux sous le seuil, une trame forte prend encore son minimum
		// absolu s'il est net : c'est ce que fait le lissage de pyin entre
		// deux voyelles. Le filtre d'octave rattrape les erreurs.
		best := yinFallback
		for k := max(t.tauMin, 2); k < t.tauMax; k++ {
			if d[k] < best {
				best, tau = d[k], k
			}
		}
	}
	if tau < 0 {
		return math.NaN()
	}
	// Interpolation parabolique autour du minimum.
	p := float64(tau)
	if a, m, z := d[tau-1], d[tau], d[tau+1]; a+z-2*m != 0 {
		off := 0.5 * (a - z) / (a + z - 2*m)
		if math.Abs(off) < 1 {
			p += off
		}
	}
	f := float64(t.sr) / p
	if f < fMin || f > fMax {
		return math.NaN()
	}
	return 69 + 12*math.Log2(f/440)
}

// filter écarte les trames loin de la médiane de leurs voisines.
func (t *Tuner) filter() {
	for {
		i := len(t.filt)
		if i >= len(t.raw) {
			return
		}
		if i+medRadius >= len(t.raw) && !(t.eof && len(t.raw) == t.total) {
			return
		}
		m := t.raw[i]
		if !math.IsNaN(m) {
			var near []float64
			for j := max(0, i-medRadius); j <= min(len(t.raw)-1, i+medRadius); j++ {
				if !math.IsNaN(t.raw[j]) {
					near = append(near, t.raw[j])
				}
			}
			slices.Sort(near)
			if math.Abs(m-median(near)) > octaveTol {
				m = math.NaN()
			}
		}
		t.filt = append(t.filt, m)
	}
}

// median d'une tranche triée non vide, comme numpy.
func median(s []float64) float64 {
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// warmUp attend assez de voix pour en connaître le centre, puis fixe la racine.
// Le point de bascule ne dépend que des trames, pas du découpage en blocs.
func (t *Tuner) warmUp() {
	// L'attente court depuis la première trame voisée : un énoncé qui
	// commence par du silence n'a pas de centre à prendre dedans, et le prendre
	// sur rien le mettait à zéro (tout l'énoncé décalé de quatre demi-tons).
	for !t.warm && t.warmEnd < len(t.filt) {
		if !math.IsNaN(t.filt[t.warmEnd]) {
			if t.warmVoiced == 0 {
				t.warmFirst = t.warmEnd
			}
			t.warmVoiced++
		}
		t.warmEnd++
		if t.warmVoiced >= warmVoiced ||
			(t.warmVoiced > 0 && float64((t.warmEnd-t.warmFirst)*t.hop) >= warmMaxSeconds*float64(t.sr)) {
			t.warm = true
		}
	}
	if t.rooted || (!t.warm && !(t.eof && len(t.filt) == t.total)) {
		return
	}
	t.warm, t.rooted = true, true
	var voiced []float64
	for _, m := range t.filt[:t.warmEnd] {
		if !math.IsNaN(m) {
			voiced = append(voiced, m)
		}
	}
	slices.Sort(voiced)
	if len(voiced) > 0 {
		t.centre = median(voiced)
	}
	if t.rootMedian {
		r := t.rootOffset + int(math.RoundToEven(t.centre))
		t.root = ((r % 12) + 12) % 12
	} else {
		t.root = t.rootOffset
	}
}

// snap rend la note de la gamme la plus proche.
func (t *Tuner) snap(m float64) float64 {
	r := float64(t.root)
	octave := math.Floor((m - r) / 12)
	pc := m - r - 12*octave
	best, dist := 0.0, math.Inf(1)
	for _, n := range append(t.scale, 12) {
		if d := math.Abs(pc - float64(n)); d < dist {
			best, dist = float64(n), d
		}
	}
	return r + octave*12 + best
}

// tune choisit la note de chaque trame et en déduit le rapport de fréquences.
func (t *Tuner) tune() {
	for i := len(t.ratio); i < len(t.filt); i++ {
		m := t.filt[i]
		if !t.rooted && !math.IsNaN(m) {
			// Avant le centre, seules les trames muettes passent : elles ne
			// sont pas décalées, et la sortie n'attend pas la fin du silence.
			return
		}
		if math.IsNaN(m) {
			// Une consonne garde le dernier décalage : pas de saut dedans.
			t.ratio = append(t.ratio, math.Pow(2, t.last/12))
			t.f0 = append(t.f0, math.NaN())
			continue
		}
		centre := t.centre
		squeezed := centre + (1-t.p.Flatten)*(m-centre)
		// Hystérésis : la note tient jusqu'à ce que la voix la quitte
		// franchement, puis une rampe droite mène à la suivante.
		if !t.hasHel || math.Abs(squeezed-t.held) > t.p.Hold {
			next := t.snap(squeezed)
			if t.hasCur && next != t.held {
				t.step = (next - t.cur) / t.steps
			}
			t.held, t.hasHel = next, true
		}
		if !t.hasCur {
			t.cur, t.hasCur = t.held, true
		} else if t.cur != t.held {
			if math.Abs(t.held-t.cur) <= math.Abs(t.step)+1e-9 {
				t.cur = t.held
			} else {
				t.cur += t.step
			}
		}
		t.last = math.Max(-maxShift, math.Min(maxShift, t.cur-m))
		t.ratio = append(t.ratio, math.Pow(2, t.last/12))
		t.f0 = append(t.f0, 440*math.Pow(2, (m-69)/12))
	}
}

// placeMarks pose une marque d'analyse par période, sur le pic local.
func (t *Tuner) placeMarks() {
	for !t.marksDone {
		s := t.nextMark
		if s >= t.n {
			if t.eof {
				t.marksDone = true
			}
			return
		}
		fr := t.frameOf(s)
		if fr >= len(t.ratio) {
			return
		}
		f := t.f0[fr]
		voiced := !math.IsNaN(f)
		period := t.hop
		if voiced {
			period = int(float64(t.sr) / f)
			lo, hi := max(0, s-period/4), min(t.n, s+period/4+1)
			if s+period/4+1 > t.n && !t.eof {
				return
			}
			if hi > lo {
				best := lo
				for j := lo + 1; j < hi; j++ {
					if t.sample(j) > t.sample(best) {
						best = j
					}
				}
				s = best
			}
		}
		t.marks = append(t.marks, mark{s, period, voiced})
		t.nextMark = s + max(period, 16)
	}
}

// synthesise pose les grains : chacun est pris autour de la marque d'analyse
// la plus proche et reposé à la période cible. Rend l'indice jusqu'où la
// sortie est définitive.
func (t *Tuner) synthesise() int {
	for !t.synthDone {
		if t.ts >= float64(t.n) {
			if t.eof {
				t.synthDone = true
				break
			}
			return t.final()
		}
		for t.k+1 < len(t.marks) && float64(t.marks[t.k+1].t) <= t.ts {
			t.k++
		}
		var m mark
		switch {
		case t.k+1 < len(t.marks):
			m = t.marks[t.k+1]
			if t.k >= 0 && t.ts-float64(t.marks[t.k].t) <= float64(m.t)-t.ts {
				m = t.marks[t.k]
			}
		case t.marksDone && t.k >= 0:
			m = t.marks[t.k]
		default:
			return t.final()
		}
		if m.t+m.period > t.n && !t.eof {
			return t.final()
		}
		r := 1.0
		if m.voiced {
			fr := t.frameOf(m.t)
			if fr >= len(t.ratio) {
				return t.final()
			}
			if r = t.ratio[fr]; math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 {
				r = 1
			}
		}
		w := 2 * m.period
		win := t.window(w)
		start := int(t.ts) - m.period
		if need := start + w - t.accBase; need > len(t.acc) {
			t.acc = append(t.acc, make([]float64, need-len(t.acc))...)
			t.norm = append(t.norm, make([]float64, need-len(t.norm))...)
		}
		for j := 0; j < w; j++ {
			pos := start + j
			if pos < t.emitted {
				continue
			}
			t.acc[pos-t.accBase] += float64(t.sample(m.t-m.period+j)) * win[j]
			t.norm[pos-t.accBase] += win[j]
		}
		if m.voiced {
			t.ts += float64(m.period) / r
		} else {
			t.ts += float64(m.period)
		}
	}
	return t.n
}

// final : aucun grain à venir ne commence avant int(ts) - bigP.
func (t *Tuner) final() int {
	return min(t.n, max(0, int(t.ts)-t.bigP))
}

// window est une fenêtre de Hann périodique : contrairement à numpy.hanning,
// sa dernière valeur n'est pas nulle, et le dernier échantillon de l'énoncé
// garde un poids.
func (t *Tuner) window(w int) []float64 {
	if h, ok := t.hann[w]; ok {
		return h
	}
	h := make([]float64, w)
	for i := range h {
		h[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(w))
	}
	t.hann[w] = h
	return h
}

func (t *Tuner) emit(upTo int) []float32 {
	if upTo <= t.emitted {
		return nil
	}
	out := make([]float32, 0, upTo-t.emitted)
	for i := t.emitted; i < upTo; i++ {
		var a, nm float64
		if j := i - t.accBase; j < len(t.acc) {
			a, nm = t.acc[j], t.norm[j]
		}
		// Aux bords, les grains ne laissent qu'une queue de fenêtre : on
		// divise quand même, la moyenne pondérée reste juste.
		if nm < 1e-12 {
			nm = 1
		}
		out = append(out, float32(a/nm))
	}
	t.emitted = upTo
	return t.post.process(out)
}

// trim oublie l'entrée et la sortie dont plus rien ne dépend.
func (t *Tuner) trim() {
	if d := t.emitted - t.accBase; d > 1<<14 {
		t.acc = append(t.acc[:0], t.acc[d:]...)
		t.norm = append(t.norm[:0], t.norm[d:]...)
		t.accBase = t.emitted
	}
	need := min(len(t.raw)*t.hop-t.span, t.nextMark-t.bigP, int(t.ts)-3*t.bigP)
	if t.k >= 0 {
		need = min(need, t.marks[t.k].t-t.bigP)
	}
	if d := need - t.xBase; d > t.sr {
		t.x = append(t.x[:0], t.x[d:]...)
		t.xBase = need
	}
}
