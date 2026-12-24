package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fauxBureau note ce que la dictée lui demande.
type fauxBureau struct {
	ev       chan evenement
	mu       sync.Mutex
	fenetre  fenetre
	copie    string
	colle    string
	visible  bool
	echap    bool
	attendre chan struct{} // la fermeture du micro
}

func (f *fauxBureau) Evenements() <-chan evenement { return f.ev }
func (f *fauxBureau) Afficher(*image.RGBA, image.Rectangle, int) error {
	f.faire(func() { f.visible = true })
	return nil
}
func (f *fauxBureau) Cacher() error         { f.faire(func() { f.visible = false }); return nil }
func (f *fauxBureau) Echelle() int          { return 1 }
func (f *fauxBureau) Echap(b bool) error    { f.faire(func() { f.echap = b }); return nil }
func (f *fauxBureau) Copier(s string) error { f.faire(func() { f.copie = s }); return nil }
func (f *fauxBureau) Coller(w fenetre) error {
	f.faire(func() { f.colle = w.classe + ":" + f.copie })
	return nil
}
func (f *fauxBureau) Fermer() {}
func (f *fauxBureau) Fenetre() (w fenetre, err error) {
	f.faire(func() { w = f.fenetre })
	return
}
func (f *fauxBureau) faire(g func()) { f.mu.Lock(); defer f.mu.Unlock(); g() }
func (f *fauxBureau) Micro() (io.ReadCloser, error) {
	r, w := io.Pipe()
	go w.Write([]byte("son "))
	return micro{r, w}, nil
}

// micro finit comme pw-record : fermé, il rend la fin du son.
type micro struct {
	*io.PipeReader
	w *io.PipeWriter
}

func (m micro) Close() error { return m.w.Close() }

// fauxGladyss entend toujours la même phrase.
func fauxGladyss(t *testing.T, final string) *gladyss {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/audio/transcriptions/stream", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		fmt.Fprintln(w, `{"text":" bon"}`)
		_ = rc.Flush()
		son, _ := io.ReadAll(r.Body)
		if r.Context().Err() != nil {
			return
		}
		if string(son) != "son " {
			t.Errorf("son reçu : %q", son)
		}
		fmt.Fprintf(w, "{\"text\":\"jour\"}\n{\"silence\":0.5}\n{\"final\":%q}\n", final)
		if vers := r.URL.Query().Get("translate"); vers != "" {
			fmt.Fprintf(w, "{\"translation\":\"%s direct\"}\n", vers)
		}
	})
	mux.HandleFunc("/v1/translations", func(w http.ResponseWriter, r *http.Request) {
		var c struct{ Text, To string }
		_ = json.NewDecoder(r.Body).Decode(&c)
		_ = json.NewEncoder(w).Encode(map[string]string{"text": c.To + " à part " + c.Text})
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return &gladyss{adresse: strings.TrimPrefix(s.URL, "http://"), modele: "voxtral-cpu", traducteur: "gemma-cpu"}
}

func lancer(t *testing.T, final string, mode int) (*fauxBureau, *appli) {
	b := &fauxBureau{ev: make(chan evenement), fenetre: fenetre{"1", "kate"}}
	a := nouvelleAppli(b, fauxGladyss(t, final), filepath.Join(t.TempDir(), "x", "dictee.json"))
	a.mode = mode
	ctx, stop := context.WithCancel(context.Background())
	fini := make(chan struct{})
	go func() { defer close(fini); _ = a.tourner(ctx) }()
	t.Cleanup(func() { stop(); <-fini })
	return b, a
}

func attendre(t *testing.T, b *fauxBureau, quoi string, f func() bool) {
	t.Helper()
	for fin := time.Now().Add(5 * time.Second); time.Now().Before(fin); time.Sleep(5 * time.Millisecond) {
		ok := false
		b.faire(func() { ok = f() })
		if ok {
			return
		}
	}
	t.Fatalf("jamais arrivé : %s (%+v)", quoi, b.copie)
}

// dans exécute f dans la goroutine de l'appli.
func dans(a *appli, f func()) {
	fait := make(chan struct{})
	a.actions <- func() { f(); close(fait) }
	<-fait
}

func TestMaintenir(t *testing.T) {
	b, _ := lancer(t, "bonjour", 0)
	b.ev <- evenement{genre: appui}
	attendre(t, b, "la bulle", func() bool { return b.visible && b.echap })
	time.Sleep(appuiCourt)
	b.ev <- evenement{genre: relache}
	attendre(t, b, "le collage", func() bool { return b.colle == "kate:bonjour" && !b.echap })
	attendre(t, b, "la fermeture", func() bool { return !b.visible })
}

func TestAppuiCourt(t *testing.T) {
	b, a := lancer(t, "bonjour", 1)
	b.ev <- evenement{genre: appui}
	b.ev <- evenement{genre: relache}
	time.Sleep(appuiCourt + 50*time.Millisecond)
	dans(a, func() {
		if a.etat != ecoute || a.v.texte != "bon" {
			t.Errorf("état %d, texte %q", a.etat, a.v.texte)
		}
	})
	b.ev <- evenement{genre: appui}
	b.ev <- evenement{genre: relache}
	attendre(t, b, "la traduction", func() bool { return b.colle == "kate:en direct" })
}

// La langue change pendant qu'on parle, et le choix est gardé.
func TestChangerDeLangue(t *testing.T) {
	for depart, vers := range map[int]struct {
		zone    int
		attendu string
	}{0: {3, "kate:es à part bonjour"}, 1: {0, "kate:bonjour"}, 2: {1, "kate:en à part bonjour"}} {
		b, a := lancer(t, "bonjour", depart)
		b.ev <- evenement{genre: appui}
		attendre(t, b, "la bulle", func() bool { return b.visible })
		var ou image.Point
		dans(a, func() { r := a.zones.modes[vers.zone]; ou = r.Min.Add(r.Size().Div(2)) })
		b.ev <- evenement{clic, ou}
		b.ev <- evenement{genre: appui}
		attendre(t, b, vers.attendu, func() bool { return b.colle == vers.attendu })
		if n := nouvelleAppli(b, a.g, a.reglage); n.mode != vers.zone {
			t.Errorf("mode gardé : %d", n.mode)
		}
	}
}

func TestAnnuler(t *testing.T) {
	b, a := lancer(t, "bonjour", 0)
	for _, comment := range []string{"échap", "bouton"} {
		b.ev <- evenement{genre: appui}
		attendre(t, b, "la bulle", func() bool { return b.visible })
		if comment == "échap" {
			b.ev <- evenement{genre: echap}
		} else {
			var ou image.Point
			dans(a, func() { ou = a.zones.annuler.Min.Add(image.Pt(5, 5)) })
			b.ev <- evenement{clic, ou}
		}
		attendre(t, b, comment, func() bool { return !b.visible && !b.echap })
	}
	time.Sleep(queue)
	b.faire(func() {
		if b.copie != "" {
			t.Errorf("copié malgré tout : %q", b.copie)
		}
	})
}

// Quatre secondes sans un mot envoient le texte, sauf si la touche est tenue.
func TestSilence(t *testing.T) {
	b, a := lancer(t, "bonjour", 0)
	silence := func(s float64) (e etat) {
		dans(a, func() { a.ligne(context.Background(), ligne{Silence: s}, func(func()) {}); e = a.etat })
		return
	}
	b.ev <- evenement{genre: appui}
	if silence(5) != ecoute {
		t.Error("la touche est tenue")
	}
	b.ev <- evenement{genre: relache}
	if silence(3.9) != ecoute {
		t.Error("envoyé trop tôt")
	}
	if silence(4) != travail {
		t.Error("pas envoyé")
	}
	attendre(t, b, "le collage", func() bool { return b.colle == "kate:bonjour" })
}

// Le focus a changé pendant la dictée : le texte n'est pas collé ailleurs.
func TestAutreFenetre(t *testing.T) {
	b, a := lancer(t, "bonjour", 0)
	b.ev <- evenement{genre: appui}
	for pris := false; !pris; {
		dans(a, func() { pris = a.cible.id != "" })
	}
	b.faire(func() { b.fenetre = fenetre{"2", "discord"} })
	b.ev <- evenement{genre: appui}
	attendre(t, b, "la copie", func() bool { return b.copie == "bonjour" })
	attendre(t, b, "la fermeture", func() bool { return !b.visible })
	if b.colle != "" {
		t.Errorf("collé dans une autre fenêtre : %q", b.colle)
	}
}

func TestErreurs(t *testing.T) {
	b, a := lancer(t, " ", 0)
	b.ev <- evenement{genre: appui}
	b.ev <- evenement{genre: appui}
	time.Sleep(queue + 200*time.Millisecond)
	dans(a, func() {
		if a.etat != rate || a.v.texte != "Rien entendu" {
			t.Errorf("silence : %d %q", a.etat, a.v.texte)
		}
		a.g = &gladyss{adresse: "127.0.0.1:1"}
	})
	b.ev <- evenement{genre: appui}
	time.Sleep(200 * time.Millisecond)
	dans(a, func() {
		if a.etat != rate || a.v.texte != "gladyss ne répond pas" {
			t.Errorf("sans gladyss : %d %q", a.etat, a.v.texte)
		}
	})
}

// DICTEE_IMAGES=dossier écrit la bulle dans ses différents états.
func TestImages(t *testing.T) {
	dossier := os.Getenv("DICTEE_IMAGES")
	t0 := time.Now()
	for nom, e := range map[string]etat{"ecoute": ecoute, "vide": ecoute, "travail": travail, "fini": fini, "rate": rate} {
		v := vue{survol: -1, presence: 1, etat: e, message: "Collé"}
		if nom != "vide" {
			v.ajouter(strings.Repeat("Tu peux corriger le bug dans server.go, puis relancer les tests ? ", 3), t0.Add(-time.Second))
			v.ajouter("Et regarde aussi l'œil à côté.", t0)
		}
		for _, f := range []float64{.2, .5, .9, .7, .8, .4, .6, .95} {
			v.niveau(f)
		}
		for range 60 {
			v.avancer(1)
		}
		img, z := v.peindre(t0.Add(200*time.Millisecond), 2)
		if z.modes[3].Max.X*2 > z.corps.Max.X || !z.modes[0].In(image.Rectangle{z.corps.Min.Div(2), z.corps.Max.Div(2)}) {
			t.Errorf("%s : boutons hors de la bulle : %+v", nom, z)
		}
		if dossier != "" {
			f, err := os.Create(filepath.Join(dossier, nom+".png"))
			if err != nil {
				t.Fatal(err)
			}
			_ = png.Encode(f, img)
			f.Close()
		}
	}
}

func BenchmarkPeindre(b *testing.B) {
	v := vue{survol: -1, presence: 1, etat: ecoute, force: 1}
	v.ajouter(strings.Repeat("Tu peux corriger le bug ? ", 8), time.Now())
	for range b.N {
		v.avancer(1)
		v.peindre(time.Now(), 1)
	}
}
