package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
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
	// et n'est plus appelé après le retour de la méthode. Entre les mots, il
	// reçoit un texte vide et les secondes de son écoutées depuis le dernier.
	TranscribeStream(ctx context.Context, pcm io.Reader, segment func(string, float64)) (string, error)
}

// TranscribeStream charge le modèle si besoin puis transcrit pcm au fil de
// l'eau. Il suit le même cycle de vie que Transcribe.
func (t *TranscripteurDiffere) TranscribeStream(ctx context.Context, pcm io.Reader, segment func(string, float64)) (string, error) {
	m, err := t.prendre()
	if err != nil {
		return "", err
	}
	defer t.rendre()
	return transcrireFluxSansPanique(ctx, m, pcm, segment)
}

// transcrireFluxSansPanique rend en erreur une panique du modèle, comme
// transcrireSansPanique.
func transcrireFluxSansPanique(ctx context.Context, m modele, pcm io.Reader, segment func(string, float64)) (texte string, err error) {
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
func (b modeleSTT) Stream(ctx context.Context, pcm io.Reader, segment func(string, float64)) (string, error) {
	live := b.m.Stream(ctx)
	var texte string
	fini := make(chan struct{})
	go func() {
		defer close(fini)
		texte = suivre(live.Text(), func(s stt.Segment) (string, int) { return s.Text, s.Frame }, live.Frames, segment)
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
	return strings.TrimSpace(texte), nil
}

// pas est la durée d'une position des deux modèles, en secondes.
const pas = 0.08

// periodeSilence sépare deux annonces du silence écouté.
const periodeSilence = 250 * time.Millisecond

// suivre donne à segment chaque texte de textes et, entre les mots, les
// secondes de son que le modèle a écoutées depuis le dernier. Compté dans le
// son et non à l'horloge, un modèle en retard ne passe pas pour un silence.
// Avant le premier mot, rien n'est annoncé. Il rend tout le texte.
func suivre[S any](textes <-chan S, lire func(S) (string, int), position func() int, segment func(string, float64)) string {
	var sb strings.Builder
	dernier, annonce := -1, 0 // les positions du dernier mot et de la dernière annonce
	recevoir := func(s S) {
		texte, ou := lire(s)
		if texte == "" {
			return
		}
		segment(texte, 0)
		sb.WriteString(texte)
		if strings.TrimSpace(texte) != "" {
			dernier = ou
		}
	}
	tick := time.NewTicker(periodeSilence)
	defer tick.Stop()
	for {
		select {
		case s, ok := <-textes:
			if !ok {
				return sb.String()
			}
			recevoir(s)
		case <-tick.C:
			// La position d'abord : les mots d'avant elle sont déjà dans textes.
			ici := position()
			for vide := false; !vide; {
				select {
				case s, ok := <-textes:
					if !ok {
						return sb.String()
					}
					recevoir(s)
				default:
					vide = true
				}
			}
			if dernier >= 0 && ici > max(dernier, annonce) {
				annonce = ici
				segment("", float64(ici-dernier)*pas)
			}
		}
	}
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
// {"text":…} par segment, {"silence":…} entre les mots, puis {"final":…} (ou {"error":…}). Une seule à la
// fois : le modèle tient à peine le temps réel, deux flux prendraient du
// retard.
// attenteFlux est le temps qu'une transcription en direct attend la fin de
// la précédente avant le 409 : celle qu'on vient d'annuler pour reprendre
// met un instant à se fermer (le modèle vide sa fin).
var attenteFlux = 2 * time.Second

// ?translate=en (ou fr, es) ajoute, après final, le texte traduit :
// {"translation":…}, ou {"error":…} si seule la traduction a échoué.
func transcriptionsFlux(tous Transcriber, trads traducteurs) http.HandlerFunc {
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
		var trad traducteur
		var d demandeTraduction
		if q := req.URL.Query(); q.Get("translate") != "" {
			var ok bool
			if d, trad, ok = trads.demande(w, func(k string) string {
				if k == "to" {
					k = "translate"
				}
				return q.Get(k)
			}); !ok {
				return
			}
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

		if trad != nil {
			// Chargé pendant qu'on parle, il est prêt quand on se tait.
			go trad.Precharger()
		}

		var mu sync.Mutex
		enc := json.NewEncoder(w)
		ecrire := func(ligne map[string]any) {
			mu.Lock()
			defer mu.Unlock()
			if enc.Encode(ligne) == nil {
				_ = rc.Flush()
			}
		}
		texte, err := t.TranscribeStream(req.Context(), req.Body, func(s string, silence float64) {
			if s == "" {
				ecrire(map[string]any{"silence": math.Round(silence*100) / 100})
				return
			}
			ecrire(map[string]any{"text": s})
		})
		if req.Context().Err() != nil {
			return
		}
		if err != nil {
			ecrire(map[string]any{"error": err.Error()})
			return
		}
		ecrire(map[string]any{"final": texte})
		if trad == nil {
			return
		}
		traduit, err := trad.Traduire(req.Context(), d, texte)
		if err != nil {
			ecrire(map[string]any{"error": err.Error()})
			return
		}
		ecrire(map[string]any{"translation": traduit})
	}
}
