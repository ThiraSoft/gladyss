package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ThiraSoft/golem/audio/decode"
	"github.com/ThiraSoft/golem/audio/resample"
	"github.com/ThiraSoft/golem/stt"
	"github.com/ThiraSoft/golem/voxtral"
)

// Les modèles de transcription, par le nom qu'un client demande. Voxtral
// Realtime tourne sur la carte ou sur le processeur. Kyutai répond à son nom,
// et à tout le reste : « stt », son nom d'avant, un nom d'ailleurs, ou rien.
const (
	modeleKyutai     = "kyutai"
	modeleVoxtral    = "voxtral"
	modeleVoxtralCPU = "voxtral-cpu"
)

// transcripteurs range les modèles de transcription par nom. Le Transcriber
// embarqué est celui par défaut, nil quand il n'est pas configuré.
type transcripteurs struct {
	Transcriber
	nommes map[string]Transcriber
}

// choisir rend le transcripteur qu'une requête demande. nil : pas configuré.
func choisir(t Transcriber, model string) Transcriber {
	c, ok := t.(transcripteurs)
	if !ok {
		return t
	}
	switch model {
	case modeleVoxtral, modeleVoxtralCPU:
		return c.nommes[model]
	}
	return c.Transcriber
}

// NouveauVoxtral charge à la demande le modèle du fichier GGUF. carte dit s'il
// tourne sur la carte graphique ; si elle le refuse (mémoire prise par un
// autre programme), il tourne sur le processeur jusqu'au prochain chargement :
// un texte qui prend un peu de retard vaut mieux que pas de texte.
func NouveauVoxtral(fichier string, carte bool, idleTimeout time.Duration) *TranscripteurDiffere {
	return nouveauTranscripteur(func() (modele, error) {
		if !carte {
			return ouvrirVoxtral(fichier, false)
		}
		m, err := ouvrirVoxtral(fichier, true)
		if err != nil {
			log.Printf("voxtral: the card refused the model (%v), using the processor", err)
			return ouvrirVoxtral(fichier, false)
		}
		return m, nil
	}, idleTimeout)
}

func ouvrirVoxtral(fichier string, carte bool) (modele, error) {
	debut := time.Now()
	m, err := voxtral.Open(voxtral.Options{Weights: fichier})
	if err != nil {
		return nil, err
	}
	if carte {
		if err := m.UseVulkan(); err != nil {
			m.Close()
			return nil, err
		}
	}
	log.Printf("voxtral loaded in %s (card: %v)", time.Since(debut).Round(time.Millisecond), carte)
	return &modeleVox{m}, nil
}

// modeleVox adapte un voxtral.Model de golem à l'interface modele.
type modeleVox struct{ m *voxtral.Model }

func (b *modeleVox) Close() error { return b.m.Close() }

func (b *modeleVox) Transcribe(ctx context.Context, audio []byte) (string, error) {
	samples, rate, channels, err := decode.Decode(bytes.NewReader(audio))
	if err != nil {
		return "", err
	}
	if err := verifierAudio(len(samples), rate, channels); err != nil {
		return "", err
	}
	mono := resample.To(resample.Mono(samples, channels), rate, voxtral.SampleRate)
	return b.transcrire(ctx, func(l *voxtral.Live) error {
		l.Write(mono)
		return nil
	}, func(string, float64) {})
}

// Stream transcrit pcm (s16le mono à 24 kHz) au fil de la lecture. Le corps
// est lu aussi vite qu'il arrive, même quand le modèle est en retard : c'est
// en lisant que le service voit un client partir.
func (b *modeleVox) Stream(ctx context.Context, pcm io.Reader, segment func(string, float64)) (string, error) {
	return b.transcrire(ctx, func(l *voxtral.Live) error {
		conversion := resample.NewStream(stt.SampleRate, voxtral.SampleRate)
		if err := lirePCM(ctx, pcm, func(samples []float32) { l.Write(conversion.Push(samples)) }); err != nil {
			return err
		}
		l.Write(conversion.End())
		return nil
	}, segment)
}

// transcrire ouvre un flux, le nourrit et attend la fin du texte.
func (b *modeleVox) transcrire(ctx context.Context, nourrir func(*voxtral.Live) error, segment func(string, float64)) (string, error) {
	if !b.m.Vulkan() {
		defer tousLesCoeurs()()
	}
	// Un contexte à soi : une lecture qui échoue arrête aussi le modèle.
	ctx, arreter := context.WithCancel(ctx)
	defer arreter()
	live, err := b.m.Stream(ctx)
	if err != nil {
		return "", err
	}
	var texte string
	fini := make(chan struct{})
	go func() {
		defer close(fini)
		texte = suivre(live.Text(), func(s voxtral.Segment) (string, int) { return s.Text, s.Step }, live.Steps, segment)
	}()
	// Toute sortie, panique comprise, laisse le modèle libre et la goroutine
	// des segments finie.
	defer func() {
		arreter()
		_ = live.Close()
		<-fini
	}()
	if err := nourrir(live); err != nil {
		return "", err
	}
	if err := live.Close(); err != nil {
		return "", err
	}
	<-fini
	return strings.TrimSpace(texte), nil
}

// coeurs compte les transcriptions qui ont pris toute la machine.
var coeurs struct {
	sync.Mutex
	demandes, avant int
}

// tousLesCoeurs lève la limite de processeur.go le temps d'une transcription
// de Voxtral sur le processeur, et rend de quoi la remettre. La synthèse va
// déjà plus vite que la voix sur la moitié des cœurs ; Voxtral a besoin de
// tous pour la suivre. Un GOMAXPROCS donné dans l'environnement est respecté.
func tousLesCoeurs() (rendre func()) {
	if os.Getenv("GOMAXPROCS") != "" {
		return func() {}
	}
	coeurs.Lock()
	defer coeurs.Unlock()
	if coeurs.demandes == 0 {
		coeurs.avant = runtime.GOMAXPROCS(runtime.NumCPU())
	}
	coeurs.demandes++
	return func() {
		coeurs.Lock()
		defer coeurs.Unlock()
		if coeurs.demandes--; coeurs.demandes == 0 {
			runtime.GOMAXPROCS(coeurs.avant)
		}
	}
}

// Decharger ferme le modèle tout de suite s'il ne transcrit rien, sans
// attendre l'inactivité. La prochaine demande le recharge.
func (t *TranscripteurDiffere) Decharger() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.actif == nil {
		return true
	}
	if t.enCours > 0 {
		return false
	}
	_ = t.actif.Close()
	t.actif = nil
	return true
}
