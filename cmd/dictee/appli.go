package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// modes sont les quatre choix de la bulle ; vers est vide sans traduction.
var modes = []struct{ nom, vers string }{
	{"Direct", ""}, {"Anglais", "en"}, {"Français", "fr"}, {"Espagnol", "es"},
}

const (
	appuiCourt  = 350 * time.Millisecond // en dessous, la bulle reste ouverte
	silenceMax  = 4.0                    // secondes sans mot, bulle ouverte, avant d'envoyer
	queue       = 250 * time.Millisecond // de son après l'arrêt, pour le dernier mot
	dureeMax    = 9*time.Minute + 45*time.Second
	resteFini   = 1100 * time.Millisecond
	resteErreur = 3500 * time.Millisecond
	fondu       = 170 * time.Millisecond
)

type etat int

const (
	repos etat = iota
	ecoute
	travail // on ne parle plus, le texte finit d'arriver
	fini
	rate
)

// appli est la dictée. Tout son état appartient à la goroutine de tourner ;
// les autres lui envoient des actions.
type appli struct {
	s       systeme
	g       *gladyss
	reglage string
	actions chan func()

	mode    int
	etat    etat
	n       int // numéro de la dictée : les actions d'une ancienne sont ignorées
	annuler context.CancelFunc
	arreter func() // finit le son
	appuye  time.Time
	tenue   bool // la touche l'est encore
	cible   fenetre
	vers    string // la traduction demandée à gladyss avec le son
	source  string // le texte final, avant traduction
	v       vue
	apparue time.Time
	partie  time.Time // le début du fondu de sortie
	ferme   time.Time // l'heure de ce fondu, si elle est connue
	zones   zones
	souris  image.Point
	pas     int // compte les images
}

func nouvelleAppli(s systeme, g *gladyss, reglage string) *appli {
	a := &appli{s: s, g: g, reglage: reglage, actions: make(chan func(), 64)}
	var r struct{ Mode string }
	if b, err := os.ReadFile(reglage); err == nil && json.Unmarshal(b, &r) == nil {
		for i, m := range modes {
			if m.nom == r.Mode {
				a.mode = i
			}
		}
	}
	a.v.glisse = float64(a.mode)
	a.v.survol = -1
	a.souris = dehors
	return a
}

func (a *appli) tourner(ctx context.Context) error {
	defer func() {
		if a.annuler != nil {
			a.annuler()
		}
	}()
	image := time.NewTicker(time.Second / 60)
	image.Stop()
	defer image.Stop()
	anime := false
	for {
		if visible := a.etat != repos || !a.partie.IsZero(); visible != anime {
			anime = visible
			if anime {
				image.Reset(time.Second / 60)
			} else {
				image.Stop()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f := <-a.actions:
			f()
		case e, ok := <-a.s.Evenements():
			if !ok {
				return errors.New("la connexion au bureau est perdue")
			}
			a.evenement(e)
		case <-image.C:
			if err := a.dessiner(time.Now()); err != nil {
				return err
			}
		}
	}
}

func (a *appli) evenement(e evenement) {
	switch e.genre {
	case appui:
		switch a.etat {
		case ecoute:
			a.finir()
		case travail:
		default:
			a.commencer()
		}
	case relache:
		a.tenue = false
		if a.etat == ecoute && time.Since(a.appuye) >= appuiCourt {
			a.finir()
		}
	case echap:
		a.fermer()
	case souris:
		a.souris = e.ou
	case sortie:
		a.souris = dehors
	case clic:
		if a.etat != ecoute && a.etat != travail {
			return
		}
		switch z := a.zones.sous(e.ou); {
		case z == zoneAnnuler:
			a.fermer()
		case z >= 0:
			a.choisir(z)
		}
	}
}

func (a *appli) choisir(mode int) {
	if a.source != "" {
		return // la traduction est déjà partie
	}
	a.mode = mode
	b, _ := json.Marshal(map[string]string{"mode": modes[mode].nom})
	err := os.MkdirAll(filepath.Dir(a.reglage), 0o755)
	if err == nil {
		err = os.WriteFile(a.reglage, b, 0o644)
	}
	if err != nil {
		log.Print(err)
	}
}

func (a *appli) commencer() {
	if a.annuler != nil {
		a.annuler()
	}
	ctx, annuler := context.WithCancel(context.Background())
	a.n++
	n := a.n
	a.annuler = annuler
	a.appuye = time.Now()
	a.tenue = true
	a.etat = ecoute
	a.source, a.cible = "", fenetre{}
	a.v = vue{glisse: a.v.glisse, survol: -1, polices: a.v.polices, echelle: a.v.echelle}
	a.partie, a.ferme = time.Time{}, time.Time{}
	a.souris = dehors
	a.apparue = a.appuye
	a.vers = modes[a.mode].vers

	// faire exécute f dans tourner, si la dictée est encore celle-ci.
	faire := func(f func()) {
		select {
		case a.actions <- func() {
			if a.n == n && ctx.Err() == nil {
				f()
			}
		}:
		case <-ctx.Done():
		}
	}
	son := nouveauTampon()
	micro, err := a.s.Micro()
	if err != nil {
		annuler()
		a.echouer("micro : " + err.Error())
		return
	}
	context.AfterFunc(ctx, func() { micro.Close(); son.Close() })
	a.arreter = func() {
		time.AfterFunc(queue, func() { micro.Close() })
	}
	go func() {
		_, err := io.Copy(son, io.TeeReader(micro, niveaux(func(v float64) { faire(func() { a.v.niveau(v) }) })))
		son.Close()
		faire(func() {
			if a.etat == ecoute { // personne n'a demandé la fin
				annuler()
				texte := "le micro s'est arrêté"
				if err != nil {
					texte += " : " + err.Error()
				}
				a.echouer(texte)
			}
		})
	}()
	time.AfterFunc(dureeMax, func() {
		faire(func() {
			if a.etat == ecoute {
				a.finir()
			}
		})
	})
	if err := a.s.Echap(true); err != nil {
		log.Print(err)
	}
	go func() {
		f, err := a.s.Fenetre()
		if err != nil {
			log.Print(err)
		}
		faire(func() { a.cible = f })
	}()
	go func() {
		err := a.g.transcrire(ctx, son, a.vers, func(l ligne) { faire(func() { a.ligne(ctx, l, faire) }) })
		faire(func() {
			switch {
			case err != nil:
				a.manquer(err.Error())
			case a.etat == ecoute || a.etat == travail && a.source == "":
				a.manquer("gladyss s'est arrêté")
			}
		})
	}()
}

func (a *appli) finir() {
	a.etat = travail
	a.arreter()
}

// ligne reçoit une ligne de gladyss.
func (a *appli) ligne(ctx context.Context, l ligne, faire func(func())) {
	switch {
	case a.etat == fini || a.etat == rate:
	case l.Error != "" && a.vers != "-":
		a.manquer(l.Error)
	case l.Silence >= silenceMax && a.etat == ecoute && !a.tenue:
		a.finir()
	case l.Text != "":
		a.v.ajouter(l.Text, time.Now())
	case l.Final != nil:
		a.source = strings.TrimSpace(*l.Final)
		if a.source == "" {
			a.echouer("Rien entendu")
			return
		}
		a.etat = travail
		vers := modes[a.mode].vers
		if vers == "" {
			a.rendre(ctx, a.source, faire)
			return
		}
		a.v.traduit = true
		if vers != a.vers { // la langue a changé en route
			source := a.source
			go func() {
				texte, err := a.g.traduire(ctx, source, vers)
				faire(func() {
					if err != nil {
						a.manquer(err.Error())
						return
					}
					a.rendre(ctx, texte, faire)
				})
			}()
			a.vers = "-" // ce que gladyss traduit de son côté n'est plus attendu
		}
	case l.Translation != nil && modes[a.mode].vers == a.vers:
		a.rendre(ctx, *l.Translation, faire)
	}
}

// rendre copie le texte et le colle où l'on écrivait.
func (a *appli) rendre(ctx context.Context, texte string, faire func(func())) {
	a.etat = fini
	a.v.remplacer(texte, time.Now())
	a.v.message = "Copié"
	cible := a.cible
	_ = a.s.Echap(false)
	go func() {
		message, err := a.deposer(ctx, cible, texte)
		faire(func() {
			if err != nil {
				a.echouer(err.Error())
				return
			}
			a.v.message = message
			a.ferme = time.Now().Add(resteFini)
		})
	}()
}

func (a *appli) deposer(ctx context.Context, cible fenetre, texte string) (string, error) {
	if err := a.s.Copier(texte); err != nil {
		return "", err
	}
	// Le focus a pu changer pendant la dictée : on ne colle pas ailleurs.
	ici, err := a.s.Fenetre()
	if err != nil || ici.id == "" || ici.id != cible.id || ctx.Err() != nil {
		return "Copié", nil
	}
	if err := a.s.Coller(ici); err != nil {
		log.Print(err)
		return "Copié", nil
	}
	return "Collé", nil
}

// manquer dit l'erreur, et sauve dans le presse-papiers ce qui a été compris.
func (a *appli) manquer(erreur string) {
	texte := a.source
	if texte == "" {
		texte = strings.TrimSpace(a.v.texte)
	}
	if texte != "" && a.s.Copier(texte) == nil {
		erreur += ". Le texte dicté est copié"
	}
	a.echouer(erreur)
}

func (a *appli) echouer(erreur string) {
	log.Print(erreur)
	if a.annuler != nil {
		a.annuler()
	}
	a.etat = rate
	a.v.remplacer(erreur, time.Now())
	a.ferme = time.Now().Add(resteErreur)
}

func (a *appli) fermer() {
	if a.etat == repos {
		return
	}
	a.annuler()
	a.etat = repos
	a.partie = time.Now()
	if err := a.s.Echap(false); err != nil {
		log.Print(err)
	}
}

func (a *appli) dessiner(t time.Time) error {
	if !a.ferme.IsZero() && t.After(a.ferme) {
		a.ferme = time.Time{}
		a.fermer()
	}
	a.v.presence = min(1, float64(t.Sub(a.apparue))/float64(fondu))
	if !a.partie.IsZero() {
		a.v.presence = 1 - float64(t.Sub(a.partie))/float64(fondu)
		if a.v.presence <= 0 {
			a.partie = time.Time{}
			return a.s.Cacher()
		}
	}
	if a.etat != repos {
		a.v.etat = a.etat
	}
	a.v.avancer(a.mode)
	if a.pas++; a.pas%2 == 1 && !a.v.bouge(a.mode) {
		return nil
	}
	echelle := a.s.Echelle()
	img, z := a.v.peindre(t, echelle)
	a.zones = z
	a.v.survol = z.sous(a.souris) // la bulle bouge aussi sous la souris
	return a.s.Afficher(img, z.corps, echelle)
}

// niveaux mesure la force de la voix, de 0 à 1, toutes les 40 ms de son.
type niveaux func(float64)

func (f niveaux) Write(p []byte) (int, error) {
	const pas = 2 * 24000 / 25
	for i := 0; i < len(p); i += pas {
		b := p[i:min(i+pas, len(p))]
		somme := 0.0
		for j := 0; j+1 < len(b); j += 2 {
			e := float64(int16(binary.LittleEndian.Uint16(b[j:]))) / 32768
			somme += e * e
		}
		if len(b) > 1 {
			db := 20 * math.Log10(math.Sqrt(somme/float64(len(b)/2))+1e-6)
			f(max(0, min(1, (db+52)/36)))
		}
	}
	return len(p), nil
}

// zones dit où sont les boutons, en points.
type zones struct {
	corps   image.Rectangle // en pixels
	annuler image.Rectangle
	modes   [4]image.Rectangle
}

const zoneAnnuler = 100

// dehors est la place de la souris quand elle n'est pas sur la bulle.
var dehors = image.Pt(-1, -1)

func (z zones) sous(p image.Point) int {
	if p.In(z.annuler) {
		return zoneAnnuler
	}
	for i, r := range z.modes {
		if p.In(r) {
			return i
		}
	}
	return -1
}
