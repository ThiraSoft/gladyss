package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

// wayland est un client du protocole, écrit à la main : la bulle n'en demande
// que quelques messages. Il pose une surface par-dessus les fenêtres
// (layer-shell), suit la souris et simule le clavier (fake-input de KWin).
type wayland struct {
	conn    *net.UnixConn
	envoyer func(evenement)

	mu       sync.Mutex
	dernier  uint32 // numéro du dernier objet créé
	globaux  map[string]global
	tampons  map[uint32]bool   // les images que le bureau lit peut-être encore
	attentes map[uint32]func() // les wl_callback

	compositeur, shm, siege, couches, clavier uint32
	formes, forme, pointeur                   uint32

	surface, couche uint32 // zéro quand la bulle est cachée
	prete           bool   // le bureau a répondu à la création
	enAttente       *trame
	taille          image.Point
	corps           image.Rectangle
	echelle, posee  int
	souris          image.Point
}

type global struct{ nom, version uint32 }

type trame struct {
	img   *image.RGBA
	corps image.Rectangle
	e     int
}

func ouvrirWayland(envoyer func(evenement)) (*wayland, error) {
	prise := os.Getenv("WAYLAND_DISPLAY")
	if prise == "" {
		return nil, errors.New("pas de session Wayland (WAYLAND_DISPLAY est vide)")
	}
	if !filepath.IsAbs(prise) {
		prise = filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), prise)
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: prise, Net: "unix"})
	if err != nil {
		return nil, err
	}
	w := &wayland{conn: conn, envoyer: envoyer, dernier: 2, echelle: 1,
		globaux: map[string]global{}, tampons: map[uint32]bool{}, attentes: map[uint32]func(){}}
	fini := make(chan error, 1)
	go func() {
		fini <- w.lire()
		close(fini)
		envoyer(evenement{genre: -1})
	}()
	w.mu.Lock()
	w.requete(1, 1, uint32(2)) // wl_display.get_registry
	w.mu.Unlock()
	if err := w.synchroniser(fini); err != nil {
		return nil, err
	}

	w.mu.Lock()
	w.compositeur = w.lier("wl_compositor", 6)
	w.shm = w.lier("wl_shm", 1)
	w.siege = w.lier("wl_seat", 5)
	w.couches = w.lier("zwlr_layer_shell_v1", 4)
	w.formes = w.lier("wp_cursor_shape_manager_v1", 1)
	w.clavier = w.lier("org_kde_kwin_fake_input", 4)
	if w.clavier != 0 {
		w.requete(w.clavier, 0, "dictee", "coller le texte dicté")
	}
	manque := w.compositeur == 0 || w.shm == 0 || w.siege == 0 || w.couches == 0
	w.mu.Unlock()
	if manque {
		conn.Close()
		return nil, errors.New("ce bureau ne sait pas afficher la bulle (layer-shell)")
	}
	return w, w.synchroniser(fini)
}

// synchroniser attend que le bureau ait traité tout ce qui précède.
func (w *wayland) synchroniser(fini <-chan error) error {
	fait := make(chan struct{})
	w.mu.Lock()
	id := w.nouveau()
	w.attentes[id] = func() { close(fait) }
	err := w.requete(1, 0, id)
	w.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case <-fait:
		return nil
	case err := <-fini:
		return fmt.Errorf("wayland : %w", err)
	}
}

func (w *wayland) nouveau() uint32 {
	w.dernier++
	return w.dernier
}

func (w *wayland) lier(interfac string, version uint32) uint32 {
	g, ok := w.globaux[interfac]
	if !ok {
		return 0
	}
	id := w.nouveau()
	w.requete(2, 0, g.nom, interfac, min(version, g.version), id)
	return id
}

// requete envoie un message ; un *os.File part à côté des octets.
func (w *wayland) requete(objet uint32, code uint16, args ...any) error {
	b := make([]byte, 8, 64)
	var droits []byte
	for _, a := range args {
		switch a := a.(type) {
		case uint32:
			b = binary.NativeEndian.AppendUint32(b, a)
		case int:
			b = binary.NativeEndian.AppendUint32(b, uint32(int32(a)))
		case string:
			b = binary.NativeEndian.AppendUint32(b, uint32(len(a)+1))
			b = append(append(b, a...), 0)
			for len(b)%4 != 0 {
				b = append(b, 0)
			}
		case *os.File:
			droits = syscall.UnixRights(int(a.Fd()))
		default:
			panic(fmt.Sprintf("argument %T", a))
		}
	}
	binary.NativeEndian.PutUint32(b, objet)
	binary.NativeEndian.PutUint32(b[4:], uint32(len(b))<<16|uint32(code))
	_, _, err := w.conn.WriteMsgUnix(b, droits, nil)
	return err
}

func (w *wayland) lire() error {
	defer w.conn.Close()
	tete := make([]byte, 8)
	for {
		if err := lireTout(w.conn, tete); err != nil {
			return err
		}
		objet := binary.NativeEndian.Uint32(tete)
		mot := binary.NativeEndian.Uint32(tete[4:])
		if mot>>16 < 8 {
			return errors.New("message trop court")
		}
		corps := make([]byte, mot>>16-8)
		if err := lireTout(w.conn, corps); err != nil {
			return err
		}
		if err := w.recevoir(objet, uint16(mot), &message{corps}); err != nil {
			return err
		}
	}
}

func lireTout(c *net.UnixConn, b []byte) error {
	for len(b) > 0 {
		n, err := c.Read(b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// message lit les arguments d'un événement ; au-delà de sa fin, des zéros.
type message struct{ b []byte }

func (m *message) u() uint32 {
	if len(m.b) < 4 {
		m.b = nil
		return 0
	}
	v := binary.NativeEndian.Uint32(m.b)
	m.b = m.b[4:]
	return v
}

func (m *message) texte() string {
	n := int(m.u())
	if n == 0 || (n+3)&^3 > len(m.b) {
		return ""
	}
	s := string(m.b[:n-1])
	m.b = m.b[(n+3)&^3:]
	return s
}

func (m *message) point() image.Point {
	x, y := int32(m.u()), int32(m.u())
	return image.Pt(int(x>>8), int(y>>8))
}

func (w *wayland) recevoir(objet uint32, code uint16, m *message) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if f := w.attentes[objet]; f != nil {
		delete(w.attentes, objet)
		f()
		return nil
	}
	if w.tampons[objet] { // release
		delete(w.tampons, objet)
		return w.requete(objet, 0)
	}
	switch {
	case objet == 1 && code == 0:
		o, c := m.u(), m.u()
		return fmt.Errorf("objet %d, code %d : %s", o, c, m.texte())
	case objet == 1:
	case objet == 2 && code == 0:
		nom, interfac := m.u(), m.texte()
		w.globaux[interfac] = global{nom, m.u()}
	case objet == w.siege && code == 0:
		if m.u()&1 != 0 && w.pointeur == 0 {
			w.pointeur = w.nouveau()
			w.requete(w.siege, 0, w.pointeur)
			if w.formes != 0 {
				w.forme = w.nouveau()
				w.requete(w.formes, 1, w.forme, w.pointeur)
			}
		}
	case objet == w.pointeur:
		w.pointer(code, m)
	case objet == w.surface && code == 2:
		w.echelle = max(1, int(m.u()))
	case objet == w.couche && code == 0:
		if err := w.requete(w.couche, 6, m.u()); err != nil {
			return err
		}
		if !w.prete {
			w.prete = true
			if t := w.enAttente; t != nil {
				w.enAttente = nil
				return w.poser(t)
			}
		}
	case objet == w.couche && code == 1: // l'écran est parti
		return w.enlever()
	}
	return nil
}

func (w *wayland) pointer(code uint16, m *message) {
	switch code {
	case 0:
		serie := m.u()
		m.u()
		w.souris = m.point()
		if w.forme != 0 {
			w.requete(w.forme, 1, serie, uint32(1))
		}
		w.envoyer(evenement{souris, w.souris})
	case 1:
		w.envoyer(evenement{genre: sortie})
	case 2:
		m.u()
		w.souris = m.point()
		w.envoyer(evenement{souris, w.souris})
	case 3:
		m.u()
		m.u()
		if bouton, etat := m.u(), m.u(); bouton == 0x110 && etat == 1 {
			w.envoyer(evenement{clic, w.souris})
		}
	}
}

func (w *wayland) Afficher(img *image.RGBA, corps image.Rectangle, e int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := &trame{img, corps, e}
	if w.surface == 0 {
		w.surface, w.couche = w.nouveau(), w.nouveau()
		w.requete(w.compositeur, 0, w.surface)
		w.requete(w.couches, 0, w.couche, w.surface, uint32(0), uint32(3), "dictee")
		w.requete(w.couche, 1, uint32(2)) // en bas
		w.requete(w.couche, 3, 0, 0, 28, 0)
		w.requete(w.couche, 4, uint32(0)) // jamais le clavier
		w.taille, w.corps, w.posee, w.prete = image.Point{}, image.Rectangle{}, 0, false
		w.dimensionner(t)
		w.enAttente = t
		return w.requete(w.surface, 6)
	}
	if !w.prete {
		w.enAttente = t
		return nil
	}
	return w.poser(t)
}

func (w *wayland) dimensionner(t *trame) {
	if taille := t.img.Rect.Size().Div(t.e); taille != w.taille {
		w.taille = taille
		w.requete(w.couche, 0, uint32(taille.X), uint32(taille.Y))
	}
}

// poser montre une image. Chacune a sa mémoire, rendue par l'événement
// release ; si le bureau en garde trop, celle-ci est sautée.
func (w *wayland) poser(t *trame) error {
	if len(w.tampons) > 4 {
		return nil
	}
	f, err := memoire(t.img)
	if err != nil {
		return err
	}
	defer f.Close()
	w.dimensionner(t)
	if t.e != w.posee {
		w.posee = t.e
		w.requete(w.surface, 8, t.e)
	}
	if t.corps != w.corps {
		w.corps = t.corps
		c := image.Rectangle{t.corps.Min.Div(t.e), t.corps.Max.Div(t.e)}
		region := w.nouveau() // où la souris compte
		w.requete(w.compositeur, 1, region)
		w.requete(region, 1, c.Min.X, c.Min.Y, c.Dx(), c.Dy())
		w.requete(w.surface, 5, region)
		w.requete(region, 0)
	}
	bassin, tampon := w.nouveau(), w.nouveau()
	l, h := t.img.Rect.Dx(), t.img.Rect.Dy()
	w.requete(w.shm, 0, bassin, f, len(t.img.Pix))
	w.requete(bassin, 0, tampon, 0, l, h, 4*l, uint32(0))
	w.requete(bassin, 1)
	w.tampons[tampon] = true
	w.requete(w.surface, 1, tampon, 0, 0)
	w.requete(w.surface, 9, 0, 0, l, h)
	return w.requete(w.surface, 6)
}

// memoire copie l'image dans un fichier sans nom, en BGRA.
func memoire(img *image.RGBA) (*os.File, error) {
	f, err := os.CreateTemp(os.Getenv("XDG_RUNTIME_DIR"), "dictee-")
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name())
	b := make([]byte, len(img.Pix))
	for i := 0; i < len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = img.Pix[i+2], img.Pix[i+1], img.Pix[i], img.Pix[i+3]
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (w *wayland) Cacher() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.enlever()
}

func (w *wayland) enlever() error {
	if w.surface == 0 {
		return nil
	}
	w.requete(w.couche, 7)
	err := w.requete(w.surface, 0)
	w.surface, w.couche, w.enAttente = 0, 0, nil
	return err
}

func (w *wayland) Echelle() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.echelle
}

// taper appuie sur des touches dans l'ordre et les relâche dans l'autre. Les
// codes sont ceux du noyau.
func (w *wayland) taper(touches ...uint32) error {
	if err := w.touches(touches, 1); err != nil {
		return err
	}
	time.Sleep(tenue)
	envers := slices.Clone(touches)
	slices.Reverse(envers)
	return w.touches(envers, 0)
}

// tenue est la durée d'appui : une application qui lit le clavier à chaque
// image, comme neonmux, ne voit pas une touche relâchée aussitôt.
const tenue = 60 * time.Millisecond

func (w *wayland) touches(touches []uint32, etat uint32) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.clavier == 0 {
		return errors.New("ce bureau ne laisse pas simuler le clavier")
	}
	var err error
	for _, t := range touches {
		err = w.requete(w.clavier, 10, t, etat)
	}
	return err
}
