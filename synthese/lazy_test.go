package synthese

import (
	"errors"
	"testing"
)

// TestDemarrerRendLEchecDeLaFabrique : un moteur qui ne s'ouvre pas doit se
// dire avant le premier énoncé, pas en pleine phrase.
func TestDemarrerRendLEchecDeLaFabrique(t *testing.T) {
	appels := 0
	d := NouveauDiffere(func() (*Moteur, error) {
		appels++
		return nil, errors.New("voix absente")
	}, 0)
	defer d.Close()

	if err := d.Demarrer(); err == nil {
		t.Fatal("Demarrer devrait rendre l'erreur de la fabrique")
	}
	if appels != 1 {
		t.Errorf("fabrique appelée %d fois, attendu 1", appels)
	}
}

// TestDemarrerNeRechargePas : un moteur déjà ouvert n'est pas rouvert.
func TestDemarrerNeRechargePas(t *testing.T) {
	appels := 0
	d := NouveauDiffere(func() (*Moteur, error) {
		appels++
		return &Moteur{sampleRate: SampleRate}, nil
	}, 0)
	// Pas de Close : il fermerait un moteur sans poids projetés.

	for i := 0; i < 2; i++ {
		if err := d.Demarrer(); err != nil {
			t.Fatalf("Demarrer: %v", err)
		}
	}
	if appels != 1 {
		t.Errorf("fabrique appelée %d fois, attendu 1", appels)
	}
}

// TestLibererCarte : rien à faire quand le moteur dort, et rien n'est libéré
// sous un énoncé en cours.
func TestLibererCarte(t *testing.T) {
	m := &Moteur{sampleRate: SampleRate, qwen: &moteurQwen{}}
	d := NouveauDiffere(func() (*Moteur, error) { return m, nil }, 0)
	if !d.LibererCarte() {
		t.Error("moteur endormi : la carte est déjà libre")
	}
	if err := d.Demarrer(); err != nil {
		t.Fatal(err)
	}
	if !d.LibererCarte() {
		t.Error("moteur au repos : la carte devrait être libérée")
	}
	m.mu.Lock()
	if d.LibererCarte() {
		t.Error("libérée pendant un énoncé")
	}
	m.mu.Unlock()
}

// TestDechargerEnCours : un moteur pris par une demande reste chargé, même
// avant qu'elle ne parle.
func TestDechargerEnCours(t *testing.T) {
	d := NouveauDiffere(func() (*Moteur, error) { return &Moteur{sampleRate: SampleRate}, nil }, 0)
	if !d.Decharger() {
		t.Error("moteur endormi : il n'y a rien à décharger")
	}
	if _, err := d.prendre(); err != nil {
		t.Fatal(err)
	}
	if d.Decharger() || d.active == nil {
		t.Error("déchargé sous une demande")
	}
	d.rendre()
	if d.enCours != 0 {
		t.Errorf("%d demandes en cours", d.enCours)
	}
}
