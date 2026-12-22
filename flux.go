package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ThiraSoft/golem/stt"
)

// TranscripteurFlux transcrit un audio reçu au fil de l'eau.
type TranscripteurFlux interface {
	// TranscribeStream lit du PCM s16le mono à 24 kHz jusqu'à la fin de pcm.
	// segment reçoit chaque segment, possiblement depuis une autre goroutine,
	// et n'est plus appelé après le retour de la méthode.
	TranscribeStream(ctx context.Context, pcm io.Reader, segment func(string)) (string, error)
}

// TranscribeStream charge le modèle si besoin puis transcrit pcm au fil de
// l'eau. Il suit le même cycle de vie que Transcribe.
func (t *TranscripteurDiffere) TranscribeStream(ctx context.Context, pcm io.Reader, segment func(string)) (string, error) {
	m, err := t.prendre()
	if err != nil {
		return "", err
	}
	defer t.rendre()
	return transcrireFluxSansPanique(ctx, m, pcm, segment)
}

// transcrireFluxSansPanique rend en erreur une panique du modèle, comme
// transcrireSansPanique.
func transcrireFluxSansPanique(ctx context.Context, m modele, pcm io.Reader, segment func(string)) (texte string, err error) {
	defer func() {
		if r := recover(); r != nil {
			texte, err = "", fmt.Errorf("unreadable audio: %v", r)
		}
	}()
	return m.Stream(ctx, pcm, segment)
}

// pcmVersFloat convertit des échantillons s16le en flottants dans [-1, 1).
// Un octet final isolé est ignoré.
func pcmVersFloat(b []byte) []float32 {
	out := make([]float32, len(b)/2)
	for i := range out {
		out[i] = float32(int16(binary.LittleEndian.Uint16(b[2*i:]))) / 32768
	}
	return out
}

// Stream transcrit pcm (s16le mono à 24 kHz) au fil de la lecture. Le texte
// rendu est la somme des segments, sans espaces au bord.
func (b modeleSTT) Stream(ctx context.Context, pcm io.Reader, segment func(string)) (string, error) {
	live := b.m.Stream(ctx)
	var sb strings.Builder
	fini := make(chan struct{})
	go func() {
		defer close(fini)
		for seg := range live.Text() {
			segment(seg.Text)
			sb.WriteString(seg.Text)
		}
	}()
	// Toute sortie, panique comprise, ferme le flux et attend la goroutine
	// des segments : Close ne fait rien la seconde fois.
	defer func() {
		_ = live.Close()
		<-fini
	}()

	if err := lirePCM(ctx, pcm, live.Write); err != nil {
		return "", err
	}

	// Le silence final laisse golem vider le dernier mot.
	live.Write(make([]float32, int(silenceFinal.Seconds()*stt.SampleRate)))
	if err := live.Close(); err != nil {
		return "", err
	}
	<-fini
	if err := live.Err(); err != nil {
		return "", err
	}
	return strings.TrimSpace(sb.String()), nil
}

// lirePCM lit du s16le mono à 24 kHz jusqu'à sa fin et le donne à ecrire au
// fil de l'eau, dix minutes au plus.
func lirePCM(ctx context.Context, pcm io.Reader, ecrire func([]float32)) error {
	// Une lecture de pcm peut couper un échantillon en deux : l'octet isolé
	// attend la lecture suivante.
	const tailleLecture = 2 * stt.SampleRate
	limite := int(dureeMax.Seconds()) * stt.SampleRate
	buf := make([]byte, tailleLecture)
	var reste []byte
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, errLecture := pcm.Read(buf)
		if n > 0 {
			data := append(reste, buf[:n]...)
			entier := len(data) - len(data)%2
			reste = append([]byte(nil), data[entier:]...)
			samples := pcmVersFloat(data[:entier])
			total += len(samples)
			if total > limite {
				return fmt.Errorf("audio longer than %s", dureeMax)
			}
			ecrire(samples)
		}
		if errLecture == io.EOF {
			return nil
		}
		if errLecture != nil {
			return errLecture
		}
	}
}

// transcriptionsFlux implémente POST /v1/audio/transcriptions/stream : le
// corps est du PCM s16le mono à 24 kHz envoyé au fil de la parole, la
// réponse du NDJSON envoyé au fil de la transcription, une ligne
// {"text":…} par segment puis {"final":…} (ou {"error":…}). Une seule à la
// fois : le modèle tient à peine le temps réel, deux flux prendraient du
// retard.
// attenteFlux est le temps qu'une transcription en direct attend la fin de
// la précédente avant le 409 : celle qu'on vient d'annuler pour reprendre
// met un instant à se fermer (le modèle vide sa fin).
var attenteFlux = 2 * time.Second

func transcriptionsFlux(tous Transcriber) http.HandlerFunc {
	place := make(chan struct{}, 1)
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		t, _ := choisir(tous, req.URL.Query().Get("model")).(TranscripteurFlux)
		if t == nil {
			respondError(w, http.StatusServiceUnavailable, pasDeTranscription)
			return
		}
		// Le corps arrive déjà à la fréquence du modèle : rééchantillonner
		// par morceaux ferait des artefacts à chaque bord.
		if r := req.URL.Query().Get("rate"); r != "" && r != strconv.Itoa(stt.SampleRate) {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("rate must be %d", stt.SampleRate))
			return
		}
		attente := time.NewTimer(attenteFlux)
		select {
		case place <- struct{}{}:
			attente.Stop()
		case <-attente.C:
			respondError(w, http.StatusConflict, "a live transcription is already running")
			return
		case <-req.Context().Done():
			attente.Stop()
			return
		}
		defer func() { <-place }()

		// HTTP/1 : sans cela, écrire la réponse couperait la lecture du corps.
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush() // le client reçoit les en-têtes avant de finir d'envoyer

		var mu sync.Mutex
		enc := json.NewEncoder(w)
		ecrire := func(ligne map[string]string) {
			mu.Lock()
			defer mu.Unlock()
			if enc.Encode(ligne) == nil {
				_ = rc.Flush()
			}
		}
		texte, err := t.TranscribeStream(req.Context(), req.Body, func(s string) {
			ecrire(map[string]string{"text": s})
		})
		if req.Context().Err() != nil {
			return
		}
		if err != nil {
			ecrire(map[string]string{"error": err.Error()})
			return
		}
		ecrire(map[string]string{"final": texte})
	}
}
