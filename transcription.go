package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ThiraSoft/golem/stt"
)

// Transcriber transcrit un audio en texte. Le handler /v1/audio/transcriptions
// ne dépend que de cette interface.
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte) (string, error)
}

// modele est le modèle chargé : il sait transcrire et se fermer.
type modele interface {
	Transcribe(ctx context.Context, audio []byte) (string, error)
	Close() error
}

// errChargement signale que le modèle n'a pas pu se charger : ce n'est pas
// la faute du client.
var errChargement = errors.New("speech to text model failed to load")

// TranscripteurDiffere charge le modèle à la première transcription et le
// décharge après idleTimeout sans activité.
type TranscripteurDiffere struct {
	ouvrir      func() (modele, error)
	idleTimeout time.Duration

	mu      sync.Mutex
	actif   modele
	dernier time.Time
	enCours int // transcriptions en cours

	quit chan struct{}
	wg   sync.WaitGroup
}

func nouveauTranscripteur(ouvrir func() (modele, error), idleTimeout time.Duration) *TranscripteurDiffere {
	t := &TranscripteurDiffere{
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
func (t *TranscripteurDiffere) surveiller(periode time.Duration) {
	defer t.wg.Done()
	tick := time.NewTicker(periode)
	defer tick.Stop()
	for {
		select {
		case <-t.quit:
			return
		case <-tick.C:
			t.mu.Lock()
			if t.actif != nil && t.enCours == 0 && time.Since(t.dernier) >= t.idleTimeout {
				_ = t.actif.Close()
				t.actif = nil
			}
			t.mu.Unlock()
		}
	}
}

// Transcribe charge le modèle si besoin puis transcrit audio. Le verrou reste
// pris pendant le chargement pour qu'un seul appel charge le modèle.
func (t *TranscripteurDiffere) Transcribe(ctx context.Context, audio []byte) (string, error) {
	t.mu.Lock()
	if t.actif == nil {
		m, err := t.ouvrir()
		if err != nil {
			t.mu.Unlock()
			return "", fmt.Errorf("%w: %v", errChargement, err)
		}
		t.actif = m
	}
	m := t.actif
	t.enCours++
	t.mu.Unlock()

	texte, err := m.Transcribe(ctx, audio)

	t.mu.Lock()
	t.enCours--
	t.dernier = time.Now()
	t.mu.Unlock()
	return texte, err
}

// Close arrête la surveillance et ferme le modèle chargé.
func (t *TranscripteurDiffere) Close() error {
	close(t.quit)
	t.wg.Wait()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.actif == nil {
		return nil
	}
	err := t.actif.Close()
	t.actif = nil
	return err
}

// NouveauTranscripteurDiffere charge le modèle STT de dir (golem/stt).
func NouveauTranscripteurDiffere(dir string, idleTimeout time.Duration) *TranscripteurDiffere {
	return nouveauTranscripteur(func() (modele, error) {
		opts, err := stt.Locate(dir)
		if err != nil {
			return nil, err
		}
		m, err := stt.Open(opts)
		if err != nil {
			return nil, err
		}
		return modeleSTT{m}, nil
	}, idleTimeout)
}

// modeleSTT adapte un stt.Model de golem à l'interface modele.
type modeleSTT struct{ m *stt.Model }

func (b modeleSTT) Transcribe(ctx context.Context, audio []byte) (string, error) {
	var sb strings.Builder
	err := b.m.TranscribeStream(ctx, audio, func(seg stt.Segment) {
		sb.WriteString(seg.Text)
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(sb.String()), nil
}

func (b modeleSTT) Close() error { return b.m.Close() }

// transcriptions implémente POST /v1/audio/transcriptions (multipart, champ
// "file"), à la manière de l'API OpenAI.
func transcriptions(t Transcriber) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if t == nil {
			respondError(w, http.StatusServiceUnavailable, `speech to text not configured: set -stt, GLADYSS_STT or "stt" in config.json`)
			return
		}

		req.Body = http.MaxBytesReader(w, req.Body, 32<<20)
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			var tropGros *http.MaxBytesError
			if errors.As(err, &tropGros) {
				respondError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}

		fichier, _, err := req.FormFile("file")
		if err != nil {
			respondError(w, http.StatusBadRequest, "missing file")
			return
		}
		defer fichier.Close()
		audio, err := io.ReadAll(fichier)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}

		text, err := t.Transcribe(req.Context(), audio)
		if req.Context().Err() != nil {
			return
		}
		if errors.Is(err, errChargement) {
			respondError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		respondJSON(w, http.StatusOK, map[string]string{"text": text})
	}
}
