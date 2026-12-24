package main

import (
	"image"
	"image/color"
	"log"
	"math"
	"strings"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gomedium"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Les mesures de la bulle, en points.
const (
	largeur    = 620.0
	marge      = 32.0 // autour, pour l'ombre
	bord       = 20.0
	onde       = 62.0 // la place des barres, à gauche du texte
	interligne = 25.0
	lignesMax  = 4
	hBoutons   = 32.0
	rayon      = 22.0
	apparition = 450 * time.Millisecond // d'un mot, de l'ambre au clair
)

type teinte [3]float64

var (
	encre = teinte{22, 23, 26}
	clair = teinte{240, 236, 228}
	gris  = teinte{150, 152, 160}
	ambre = teinte{240, 168, 65}
	vert  = teinte{134, 201, 157}
	rouge = teinte{239, 100, 97}
	blanc = teinte{255, 255, 255}
)

func (c teinte) vers(d teinte, t float64) teinte {
	for i := range c {
		c[i] += (d[i] - c[i]) * t
	}
	return c
}

// vue est ce que la bulle montre.
type vue struct {
	etat     etat
	texte    string
	mots     []arrivee
	traduit  bool // on attend la traduction
	message  string
	survol   int
	presence float64 // de 0, cachée, à 1

	force      float64 // de la voix, la dernière mesure
	lisse      float64
	trace      [8]float64 // les forces passées, la plus récente d'abord
	glisse     float64    // où est le curseur des modes
	hauteur    float64
	attenuee   float64
	couleur    teinte // des barres
	teintePose bool

	polices polices
	echelle int // des polices
}

// arrivee dit quand le texte a été écrit à partir de cet octet.
type arrivee struct {
	debut int
	quand time.Time
}

func (v *vue) ajouter(texte string, t time.Time) {
	if v.texte == "" {
		texte = strings.TrimLeft(texte, " ")
	}
	v.mots = append(v.mots, arrivee{len(v.texte), t})
	v.texte += texte
}

func (v *vue) remplacer(texte string, t time.Time) {
	v.traduit = false
	if texte == v.texte {
		return
	}
	v.texte, v.mots = texte, []arrivee{{0, t}}
}

func (v *vue) niveau(f float64) {
	v.force = f
	copy(v.trace[1:], v.trace[:])
	v.trace[0] = f
}

// bouge dit si la bulle se déplace : le reste se contente de moitié moins
// d'images.
func (v *vue) bouge(mode int) bool {
	return v.presence < 1 || v.hauteur != math.Round(v.hauteur) || math.Abs(v.glisse-float64(mode)) > 0.01
}

// avancer fait un pas des animations, d'un soixantième de seconde.
func (v *vue) avancer(mode int) {
	v.glisse += (float64(mode) - v.glisse) * 0.22
	v.lisse += (v.force - v.lisse) * 0.2
	but := 0.0
	if v.traduit {
		but = 1
	}
	v.attenuee += (but - v.attenuee) * 0.15
	c := map[etat]teinte{ecoute: ambre, travail: clair, fini: vert, rate: rouge}[v.etat]
	if !v.teintePose {
		v.couleur, v.teintePose = c, true
	}
	v.couleur = v.couleur.vers(c, 0.15)
}

// polices garde les deux graisses à une échelle.
type polices struct{ texte, bouton font.Face }

func (v *vue) lesPolices(echelle int) polices {
	p := v.polices
	if v.echelle != echelle {
		face := func(ttf []byte, taille float64) font.Face {
			f, err := opentype.Parse(ttf)
			if err != nil {
				log.Fatal(err)
			}
			face, err := opentype.NewFace(f, &opentype.FaceOptions{Size: taille * float64(echelle), DPI: 72})
			if err != nil {
				log.Fatal(err)
			}
			return face
		}
		p = polices{face(goregular.TTF, 17), face(gomedium.TTF, 13)}
		v.polices, v.echelle = p, echelle
	}
	return p
}

// mot est un mot placé : sa ligne et son abscisse, en pixels.
type mot struct {
	texte string
	debut int
	ligne int
	x     float64
}

// composer coupe le texte en lignes de large pixels.
func composer(f font.Face, texte string, large float64) (mots []mot, lignes int) {
	espace := float64(font.MeasureString(f, " ")) / 64
	x, ligne := 0.0, 0
	for i := 0; i < len(texte); {
		if texte[i] == ' ' || texte[i] == '\n' || texte[i] == '\t' {
			i++
			continue
		}
		fin := len(texte)
		if n := strings.IndexAny(texte[i:], " \n\t"); n >= 0 {
			fin = i + n
		}
		l := float64(font.MeasureString(f, texte[i:fin])) / 64
		if x > 0 && x+l > large {
			x, ligne = 0, ligne+1
		}
		mots = append(mots, mot{texte[i:fin], i, ligne, x})
		x += l + espace
		i = fin
	}
	return mots, ligne + 1
}

// peindre dessine la bulle, et dit où sont ses boutons.
func (v *vue) peindre(t time.Time, echelle int) (*image.RGBA, zones) {
	e := float64(echelle)
	f := v.lesPolices(echelle)
	texte, vide := v.texte, v.texte == ""
	if vide {
		texte = "J'écoute…"
		if v.etat == travail {
			texte = "Je transcris…"
		}
	}
	xTexte := marge + bord + onde
	mots, lignes := composer(f.texte, texte, (marge+largeur-bord-xTexte)*e)
	vues := min(lignes, lignesMax)
	voulue := bord + float64(vues)*interligne + 16 + hBoutons + 14
	if v.hauteur == 0 {
		v.hauteur = voulue
	}
	v.hauteur += (voulue - v.hauteur) * 0.25
	if math.Abs(voulue-v.hauteur) < 0.5 {
		v.hauteur = voulue
	}
	h := math.Round(v.hauteur)

	// Entrée et sortie : un fondu, et quelques points de montée.
	p := v.presence * v.presence * (3 - 2*v.presence)
	img := image.NewRGBA(image.Rect(0, 0, int((largeur+2*marge)*e), int((h+2*marge)*e)))
	o := toile{img, e, p}
	haut := marge + math.Round((1-p)*12)
	o.fond(marge, haut, largeur, h, rayon, v.couleur, 0.10+0.55*v.lisse)

	v.barres(o, t, marge+bord, haut+bord+interligne/2)

	// Le texte : les dernières lignes, chaque mot arrive en ambre.
	for _, m := range mots {
		ligne := m.ligne - (lignes - vues)
		if ligne < 0 {
			continue
		}
		c, alpha := clair, 1.0
		if vide {
			c, alpha = gris, 0.75+0.25*math.Sin(float64(t.UnixMilli())/350)
		} else {
			ne := t
			for _, a := range v.mots {
				if a.debut <= m.debut {
					ne = a.quand
				}
			}
			if age := float64(t.Sub(ne)) / float64(apparition); age < 1 {
				age = max(0, age)
				c, alpha = v.couleur.vers(clair, age*age), min(1, 0.25+age*2)
			}
			alpha *= 1 - 0.5*v.attenuee
		}
		o.ecrire(f.texte, m.texte, xTexte*e+m.x, (haut+bord+float64(ligne)*interligne+18)*e, c, alpha)
	}

	// La rangée du bas.
	var z zones
	y := haut + h - 14 - hBoutons
	z.corps = image.Rect(int(marge*e), int(haut*e), int((marge+largeur)*e), int((haut+h)*e))
	ligneBouton := y + hBoutons/2 + 4.5
	switch v.etat {
	case fini:
		o.pave(marge+bord+2, y+hBoutons/2-3.5, 7, 7, 3.5, vert, 1)
		o.ecrire(f.bouton, v.message, (marge+bord+17)*e, ligneBouton*e, vert, 1)
	case rate:
	default:
		z.annuler = rectangle(marge+bord-10, y, 78, hBoutons)
		c := gris
		if v.survol == zoneAnnuler {
			o.pave(marge+bord-10, y, 78, hBoutons, hBoutons/2, blanc, 0.07)
			c = clair
		}
		o.ecrire(f.bouton, "Annuler", (marge+bord+4)*e, ligneBouton*e, c, 1)
	}
	const lBouton = 86.0
	x0 := marge + largeur - 14 - lBouton*float64(len(modes))
	o.pave(x0, y, lBouton*float64(len(modes)), hBoutons, hBoutons/2, blanc, 0.06)
	o.pave(x0+v.glisse*lBouton+2, y+2, lBouton-4, hBoutons-4, hBoutons/2-2, clair, 0.95)
	for i, m := range modes {
		z.modes[i] = rectangle(x0+float64(i)*lBouton, y, lBouton, hBoutons)
		c := gris
		if v.survol == i {
			c = clair
		}
		c = c.vers(encre, max(0, 1-math.Abs(v.glisse-float64(i))))
		l := float64(font.MeasureString(f.bouton, m.nom)) / 64
		o.ecrire(f.bouton, m.nom, (x0+(float64(i)+0.5)*lBouton)*e-l/2, ligneBouton*e, c, 1)
	}
	return img, z
}

// barres dessine la voix : le présent au centre, le passé vers les bords.
func (v *vue) barres(o toile, t time.Time, x, y float64) {
	const n, l, ecart = 7, 4.0, 3.0
	for i := 0; i < n; i++ {
		d := i - n/2
		if d < 0 {
			d = -d
		}
		h := l
		switch v.etat {
		case ecoute:
			f := v.trace[d*2]
			if d == 0 {
				f = v.lisse
			}
			h += f * (30 - 5*float64(d))
		case travail:
			h += 9 * (1 + math.Sin(float64(t.UnixMilli())/130-float64(i)*0.8)) / 2
		}
		o.pave(x+float64(i)*(l+ecart), y-h/2, l, h, l/2, v.couleur, 1-0.12*float64(d))
	}
}

func rectangle(x, y, l, h float64) image.Rectangle {
	return image.Rect(int(x), int(y), int(x+l), int(y+h))
}

// toile dessine en points sur une image de e pixels par point.
type toile struct {
	img   *image.RGBA
	e     float64
	alpha float64
}

// distance est celle d'un point au bord d'un rectangle arrondi centré en 0,
// négative dedans.
func distance(x, y, dl, dh, r float64) float64 {
	qx, qy := math.Abs(x)-dl+r, math.Abs(y)-dh+r
	if qx <= 0 || qy <= 0 {
		return max(qx, qy) - r
	}
	return math.Sqrt(qx*qx+qy*qy) - r
}

// poser mélange une couleur au pixel qui commence à l'octet i.
func (o toile) poser(i int, c teinte, a float64) {
	a *= o.alpha
	if a <= 0 {
		return
	}
	p := o.img.Pix[i : i+4 : i+4]
	for k := range c {
		p[k] = uint8(c[k]*a + float64(p[k])*(1-a) + 0.5)
	}
	p[3] = uint8(255*a + float64(p[3])*(1-a) + 0.5)
}

// pave remplit un rectangle arrondi.
func (o toile) pave(x, y, l, h, r float64, c teinte, a float64) {
	x, y, l, h, r = x*o.e, y*o.e, l*o.e, h*o.e, r*o.e
	zone := image.Rect(int(x), int(y), int(math.Ceil(x+l)), int(math.Ceil(y+h))).Intersect(o.img.Rect)
	for py := zone.Min.Y; py < zone.Max.Y; py++ {
		for px := zone.Min.X; px < zone.Max.X; px++ {
			d := distance(float64(px)+0.5-x-l/2, float64(py)+0.5-y-h/2, l/2, h/2, r)
			o.poser(o.img.PixOffset(px, py), c, a*max(0, min(1, 0.5-d)))
		}
	}
}

// fond dessine l'ombre, le fond, et le liseré qui s'éclaire avec la voix.
func (o toile) fond(x, y, l, h, r float64, lueur teinte, force float64) {
	const etendue = 26.0
	for py := 0; py < o.img.Rect.Dy(); py++ {
		cy := (float64(py)+0.5)/o.e - y - h/2
		for px := 0; px < o.img.Rect.Dx(); px++ {
			cx := (float64(px)+0.5)/o.e - x - l/2
			// Le milieu, où il n'y a ni ombre ni liseré.
			d := -r
			if math.Abs(cx) > l/2-r || math.Abs(cy) > h/2-r {
				d = distance(cx, cy, l/2, h/2, r)
			}
			i := o.img.PixOffset(px, py)
			if d > -1 {
				ombre := distance(cx, cy-5, l/2, h/2, r)
				if q := 1 - max(0, ombre)/etendue; q > 0 {
					o.poser(i, teinte{}, 0.38*q*q*q)
				}
				if q := 1 - d/14; q > 0 && d > 0 {
					o.poser(i, lueur, 0.30*force*q*q)
				}
			}
			dedans := max(0, min(1, 0.5-d*o.e))
			if dedans == 0 {
				continue
			}
			clarte := max(0, -cy/h) * 0.10
			o.poser(i, encre.vers(blanc, clarte), dedans)
			// La lueur part des barres, à gauche.
			if q := 1 - (cx+l/2)/230; q > 0 {
				o.poser(i, lueur, 0.16*force*q*q*dedans)
			}
			if b := max(0, 1-math.Abs(d+0.6)); b > 0 {
				o.poser(i, blanc.vers(lueur, min(1, force*1.4)), (0.13+0.5*force)*b)
			}
		}
	}
}

// ecrire pose un texte, x et y en pixels, y sur la ligne de base.
func (o toile) ecrire(f font.Face, texte string, x, y float64, c teinte, a float64) {
	a = max(0, min(1, a*o.alpha))
	d := font.Drawer{
		Dst:  o.img,
		Src:  image.NewUniform(color.NRGBA{uint8(c[0]), uint8(c[1]), uint8(c[2]), uint8(255 * a)}),
		Face: f,
		Dot:  fixed.Point26_6{X: fixed.Int26_6(x * 64), Y: fixed.Int26_6(math.Round(y) * 64)},
	}
	d.DrawString(texte)
}
