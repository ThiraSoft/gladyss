package autotune

import "math"

// post finit le son comme la chaîne ffmpeg de la référence :
// highpass=f=90, aecho=0.9:0.9:5|11:m|0.6m (si m > 0), alimiter=limit=0.95.
type post struct {
	// Passe-haut : biquad de Butterworth (Q = 1/√2), forme directe I.
	b0, b1, b2, a1, a2 float64
	x1, x2, y1, y2     float64

	metal  float64
	d1, d2 int
	ring   []float64 // entrées passées du peigne, ring[pos % len]
	pos    int

	// Limiteur à anticipation : le gain de l'échantillon m est la moyenne,
	// sur [m-a, m], du minimum du gain requis sur [j, j+2a]. Il ne dépasse
	// donc jamais le gain requis et n'a pas de marche. Il remonte ensuite au
	// rythme du relâchement.
	a       int
	pend    []float64 // échantillons en attente, les 2a derniers au plus
	sHist   []float64 // les a+1 derniers minima glissants
	sSum    float64
	gain    float64
	release float64
}

func newPost(sr int, metal float64) *post {
	w0 := 2 * math.Pi * highpassHz / float64(sr)
	cw, alpha := math.Cos(w0), math.Sin(w0)/(2*math.Sqrt2/2)
	a0 := 1 + alpha
	p := &post{
		b0: (1 + cw) / 2 / a0, b1: -(1 + cw) / a0, b2: (1 + cw) / 2 / a0,
		a1: -2 * cw / a0, a2: (1 - alpha) / a0,
		metal: metal,
		d1:    combFirstMs * sr / 1000, d2: combSecondMs * sr / 1000,
		a:       int(limitAttack * float64(sr)),
		gain:    1,
		release: 1 - math.Exp(-1/(limitRelease*float64(sr))),
	}
	p.ring = make([]float64, p.d2+1)
	return p
}

// delay est le retard du limiteur, en échantillons.
func (p *post) delay() int { return 2 * p.a }

func (p *post) process(in []float32) []float32 {
	out := make([]float32, 0, len(in))
	for _, v := range in {
		x := float64(v)
		y := p.b0*x + p.b1*p.x1 + p.b2*p.x2 - p.a1*p.y1 - p.a2*p.y2
		p.x2, p.x1, p.y2, p.y1 = p.x1, x, p.y1, y
		if p.metal > 0 {
			n := len(p.ring)
			p.ring[p.pos%n] = y
			e1 := p.ring[(p.pos-p.d1+n*2)%n]
			e2 := p.ring[(p.pos-p.d2+n*2)%n]
			if p.pos < p.d1 {
				e1 = 0
			}
			if p.pos < p.d2 {
				e2 = 0
			}
			p.pos++
			y = 0.9 * (0.9*y + p.metal*e1 + combSecondGain*p.metal*e2)
		}
		out = p.limit(out, y, false)
	}
	return out
}

// flush vide l'anticipation du limiteur.
func (p *post) flush() []float32 {
	var out []float32
	for len(p.pend) > 0 {
		out = p.limit(out, 0, true)
	}
	return out
}

func required(v float64) float64 {
	if a := math.Abs(v); a > limitLevel {
		return limitLevel / a
	}
	return 1
}

// limit prend un échantillon (aucun si draining) et rend celui qui sort de
// l'anticipation, une fois connu le gain requis sur les 2a suivants.
func (p *post) limit(out []float32, v float64, draining bool) []float32 {
	if !draining {
		p.pend = append(p.pend, v)
		if len(p.pend) <= 2*p.a {
			return out
		}
	}
	s := 1.0
	for _, w := range p.pend {
		s = min(s, required(w))
	}
	if p.sHist == nil {
		// Les minima d'avant le premier couvrent tous l'échantillon 0 : le
		// premier minimum les borne.
		for range p.a {
			p.sHist = append(p.sHist, s)
			p.sSum += s
		}
	}
	p.sHist = append(p.sHist, s)
	p.sSum += s
	if len(p.sHist) > p.a+1 {
		p.sSum -= p.sHist[0]
		p.sHist = p.sHist[1:]
	}
	box := p.sSum / float64(p.a+1)
	g := min(box, p.gain+(1-p.gain)*p.release)
	p.gain = g
	x := p.pend[0]
	p.pend = p.pend[1:]
	// alimiter remet le plafond à 0 dBFS (level=1).
	return append(out, float32(x*g/limitLevel))
}
