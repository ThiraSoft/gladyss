package synthese

import (
	"context"
	"io"
	"log"
	"runtime/debug"
	"sync"
	"time"
)

// SampleRate est le taux du modèle Pocket TTS, connu avant tout
// démarrage : les en-têtes HTTP peuvent en dépendre sans réveiller le moteur.
const SampleRate = 24000

// Differe charge le moteur au premier énoncé plutôt qu'à l'ouverture, et le
// décharge après une période d'inactivité. Entre deux réveils, aucun modèle
// en mémoire : l'appelant (le service HTTP de gladyss, ou nova) reste léger
// tant que personne ne parle.
type Differe struct {
	factory     func() (*Moteur, error)
	idleTimeout time.Duration

	mu          sync.Mutex
	active      *Moteur
	enCours     int // demandes qui tiennent le moteur : il n'est pas déchargé
	lastUsed    time.Time
	knownVoices []string
	sampleRate  int

	quit chan struct{}
	wg   sync.WaitGroup
}

// NouveauDiffere prend la même fabrique que Ouvrir, différée : elle
// n'est appelée qu'à la première demande. idleTimeout règle le délai avant
// déchargement automatique ; 0 désactive le déchargement.
func NouveauDiffere(factory func() (*Moteur, error), idleTimeout time.Duration) *Differe {
	m := &Differe{
		factory:     factory,
		idleTimeout: idleTimeout,
		quit:        make(chan struct{}),
	}
	if idleTimeout > 0 {
		m.wg.Add(1)
		go m.watchIdle()
	}
	return m
}

// ensureStarted renvoie le moteur actif, en le démarrant si besoin. Le
// verrou reste posé pendant tout le démarrage : deux demandes simultanées au
// réveil ne doivent charger le modèle qu'une fois.
func (m *Differe) ensureStarted() (*Moteur, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.demarrer()
}

// prendre est ensureStarted pour une demande, qui finit par rendre.
func (m *Differe) prendre() (*Moteur, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	engine, err := m.demarrer()
	if err == nil {
		m.enCours++
	}
	return engine, err
}

func (m *Differe) rendre() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enCours--
	m.lastUsed = time.Now()
}

// demarrer s'appelle avec le verrou.
func (m *Differe) demarrer() (*Moteur, error) {
	m.lastUsed = time.Now()
	if m.active != nil {
		return m.active, nil
	}

	log.Println("waking engine — loading model…")
	engine, err := m.factory()
	if err != nil {
		return nil, err
	}
	m.active = engine
	m.knownVoices = engine.Voices()
	m.sampleRate = engine.SampleRate()
	return engine, nil
}

// Demarrer charge le moteur tout de suite s'il ne tourne pas, sans rien
// synthétiser. Un appelant qui veut savoir avant le premier énoncé si le
// moteur s'ouvre (voix absente, fichier corrompu) s'en sert pour dire l'échec
// au lieu de le découvrir en pleine phrase.
func (m *Differe) Demarrer() error {
	_, err := m.ensureStarted()
	return err
}

func (m *Differe) Speak(ctx context.Context, e Enonce) error {
	engine, err := m.prendre()
	if err != nil {
		return err
	}
	defer m.rendre()
	return engine.Speak(ctx, e)
}

// Preparer réveille le moteur et charge ce dont l'énoncé aura besoin
// (cf. Moteur.Preparer).
func (m *Differe) Preparer(e Enonce) error {
	engine, err := m.prendre()
	if err != nil {
		return err
	}
	defer m.rendre()
	return engine.Preparer(e)
}

func (m *Differe) SynthesizeTo(ctx context.Context, e Enonce, out io.Writer) (int, error) {
	engine, err := m.prendre()
	if err != nil {
		return m.SampleRate(), err
	}
	defer m.rendre()
	return engine.SynthesizeTo(ctx, e, out)
}

// SampleRate est renvoyé sans réveiller le moteur : c'est une
// constante du modèle, connue avant toute synthèse.
func (m *Differe) SampleRate() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sampleRate != 0 {
		return m.sampleRate
	}
	return SampleRate
}

// Voices renvoie le catalogue connu. Vide tant que le moteur n'a jamais
// démarré — la validation des noms de voix est alors désactivée (cf.
// newServer), comme pour un service qui n'a pas encore de catalogue.
func (m *Differe) Voices() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.knownVoices
}

// LibererCarte est Moteur.LibererCarte, sans réveiller un moteur qui dort.
func (m *Differe) LibererCarte() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active == nil || m.active.LibererCarte()
}

// Decharger ferme le moteur entier, Pocket et Qwen, sans attendre
// l'inactivité. Faux s'il sert.
func (m *Differe) Decharger() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return true
	}
	if m.enCours > 0 || !m.active.FermerSiLibre() {
		return false
	}
	m.active = nil
	debug.FreeOSMemory()
	return true
}

func (m *Differe) watchIdle() {
	defer m.wg.Done()
	check := time.NewTicker(time.Minute)
	defer check.Stop()
	for {
		select {
		case <-check.C:
			m.unloadIfIdle()
		case <-m.quit:
			return
		}
	}
}

func (m *Differe) unloadIfIdle() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || m.enCours > 0 || time.Since(m.lastUsed) < m.idleTimeout {
		return
	}
	if !m.active.FermerSiLibre() {
		return // un énoncé plus long que le délai : au prochain tour
	}
	log.Printf("engine unloaded after %s of inactivity", m.idleTimeout)
	m.active = nil
}

// Close arrête le moteur s'il tourne et la surveillance d'inactivité.
func (m *Differe) Close() error {
	close(m.quit)
	m.wg.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil {
		err := m.active.Close()
		m.active = nil
		return err
	}
	return nil
}
