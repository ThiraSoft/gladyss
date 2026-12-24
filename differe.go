package main

import (
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"sync"
	"time"
)

// errChargement signale que le modèle n'a pas pu se charger : ce n'est pas
// la faute du client.
var errChargement = errors.New("model failed to load")

// errFerme répond aux demandes arrivées après l'arrêt du service.
var errFerme = fmt.Errorf("%w: service shutting down", errChargement)

// differe charge un modèle à la première demande et le décharge après
// idleTimeout sans activité.
type differe[M io.Closer] struct {
	ouvrir      func() (M, error)
	idleTimeout time.Duration

	mu      sync.Mutex
	actif   M
	charge  bool // actif est ouvert
	dernier time.Time
	enCours int  // demandes en cours
	ferme   bool // Close a été appelé : plus de chargement

	quit chan struct{}
	wg   sync.WaitGroup
}

func nouveauDiffere[M io.Closer](ouvrir func() (M, error), idleTimeout time.Duration) *differe[M] {
	t := &differe[M]{
		ouvrir:      ouvrir,
		idleTimeout: idleTimeout,
		quit:        make(chan struct{}),
	}
	if idleTimeout > 0 {
		periode := min(idleTimeout/2, time.Minute)
		if periode <= 0 {
			periode = idleTimeout
		}
		t.wg.Add(1)
		go t.surveiller(periode)
	}
	return t
}

// surveiller ferme le modèle quand il est resté inactif assez longtemps.
func (t *differe[M]) surveiller(periode time.Duration) {
	defer t.wg.Done()
	tick := time.NewTicker(periode)
	defer tick.Stop()
	for {
		select {
		case <-t.quit:
			return
		case <-tick.C:
			t.mu.Lock()
			if t.charge && t.enCours == 0 && time.Since(t.dernier) >= t.idleTimeout {
				_ = t.fermer()
			}
			t.mu.Unlock()
		}
	}
}

// prendre charge le modèle si besoin et compte une transcription en cours.
// Le verrou reste pris pendant le chargement pour qu'un seul appel charge le
// modèle. Chaque prendre réussi doit être suivi d'un rendre.
func (t *differe[M]) prendre() (M, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ferme {
		var rien M
		return rien, errFerme
	}
	if !t.charge {
		m, err := t.ouvrir()
		if err != nil {
			var rien M
			return rien, fmt.Errorf("%w: %v", errChargement, err)
		}
		t.actif, t.charge = m, true
	}
	t.enCours++
	return t.actif, nil
}

// rendre termine une transcription commencée par prendre. Il est en defer :
// une panique du décodeur ne doit pas laisser enCours à 1, ce qui garderait
// le modèle chargé pour toujours.
func (t *differe[M]) rendre() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.enCours--
	t.dernier = time.Now()
	// Close est passé pendant la transcription : c'est la dernière en
	// cours qui ferme le modèle, jamais Close sous ses pieds.
	if t.ferme && t.enCours == 0 && t.charge {
		_ = t.fermer()
	}
}

// Close arrête la surveillance et ferme le modèle chargé. Une transcription en
// cours garde le modèle jusqu'à sa fin et le ferme elle-même : à l'arrêt du
// service, Close ne doit ni attendre une transcription de 40 s ni libérer des
// poids encore lus. Un second appel ne fait rien.
func (t *differe[M]) Close() error {
	t.mu.Lock()
	if t.ferme {
		t.mu.Unlock()
		return nil
	}
	t.ferme = true
	t.mu.Unlock()

	close(t.quit)
	t.wg.Wait()

	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.charge || t.enCours > 0 {
		return nil
	}
	return t.fermer()
}

// fermer ferme le modèle chargé, le verrou tenu.
func (t *differe[M]) fermer() error {
	err := t.actif.Close()
	var rien M
	t.actif, t.charge = rien, false
	// Go garde pour lui la mémoire des poids, des gigaoctets, jusqu'à un
	// prochain ramassage qu'un service au repos ne fait pas.
	debug.FreeOSMemory()
	return err
}

// Decharger ferme le modèle tout de suite s'il ne fait rien, sans attendre
// l'inactivité : faux s'il travaille. La prochaine demande le recharge.
func (t *differe[M]) Decharger() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.charge {
		return true
	}
	if t.enCours > 0 {
		return false
	}
	_ = t.fermer()
	return true
}
