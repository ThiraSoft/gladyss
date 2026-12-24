package main

import (
	"image"
	"io"
)

// systeme est ce que la dictée demande au bureau. Une réalisation par
// système ; tout le reste du programme est commun.
type systeme interface {
	// Evenements donne le raccourci, Échap et la souris. Fermé, le bureau
	// est parti.
	Evenements() <-chan evenement
	// Afficher montre l'image, prémultipliée, en bas de l'écran et sans
	// prendre le focus. Seul corps reçoit les clics, en pixels de l'image.
	Afficher(img *image.RGBA, corps image.Rectangle, echelle int) error
	Cacher() error
	// Echelle est le nombre de pixels par point.
	Echelle() int
	// Echap demande, ou non, à recevoir la touche.
	Echap(bool) error
	// Micro donne du PCM s16le mono à 24 kHz.
	Micro() (io.ReadCloser, error)
	Fenetre() (fenetre, error)
	Copier(texte string) error
	// Coller envoie le raccourci pour coller à la fenêtre f, qui a le focus.
	Coller(f fenetre) error
	Fermer()
}

// fenetre est une fenêtre du bureau ; sans id, il n'y en a pas.
type fenetre struct{ id, classe string }

type genre int

const (
	appui genre = iota
	relache
	echap
	souris // la souris a bougé en ou
	sortie // la souris a quitté la bulle
	clic
)

type evenement struct {
	genre genre
	ou    image.Point // en points
}
