package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ThiraSoft/golem/audio/decode"
	"github.com/ThiraSoft/golem/audio/resample"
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
	Stream(ctx context.Context, pcm io.Reader, segment func(string, float64)) (string, error)
	Close() error
}

// errChargement signale que le modèle n'a pas pu se charger : ce n'est pas
// la faute du client.
var errChargement = errors.New("speech to text model failed to load")

// errFerme répond aux demandes arrivées après l'arrêt du service.
var errFerme = fmt.Errorf("%w: service shutting down", errChargement)

// TranscripteurDiffere charge le modèle à la première transcription et le
// décharge après idleTimeout sans activité.
type TranscripteurDiffere struct {
	ouvrir      func() (modele, error)
	idleTimeout time.Duration

	mu      sync.Mutex
	actif   modele
	dernier time.Time
	enCours int  // transcriptions en cours
	ferme   bool // Close a été appelé : plus de chargement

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

// Transcribe charge le modèle si besoin puis transcrit audio.
func (t *TranscripteurDiffere) Transcribe(ctx context.Context, audio []byte) (string, error) {
	m, err := t.prendre()
	if err != nil {
		return "", err
	}
	defer t.rendre()
	return transcrireSansPanique(ctx, m, audio)
}

// prendre charge le modèle si besoin et compte une transcription en cours.
// Le verrou reste pris pendant le chargement pour qu'un seul appel charge le
// modèle. Chaque prendre réussi doit être suivi d'un rendre.
func (t *TranscripteurDiffere) prendre() (modele, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ferme {
		return nil, errFerme
	}
	if t.actif == nil {
		m, err := t.ouvrir()
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errChargement, err)
		}
		t.actif = m
	}
	t.enCours++
	return t.actif, nil
}

// rendre termine une transcription commencée par prendre. Il est en defer :
// une panique du décodeur ne doit pas laisser enCours à 1, ce qui garderait
// le modèle chargé pour toujours.
func (t *TranscripteurDiffere) rendre() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.enCours--
	t.dernier = time.Now()
	// Close est passé pendant la transcription : c'est la dernière en
	// cours qui ferme le modèle, jamais Close sous ses pieds.
	if t.ferme && t.enCours == 0 && t.actif != nil {
		_ = t.actif.Close()
		t.actif = nil
	}
}

// transcrireSansPanique rend en erreur une panique du modèle : les décodeurs
// de golem paniquent sur certains fichiers forgés.
func transcrireSansPanique(ctx context.Context, m modele, audio []byte) (texte string, err error) {
	defer func() {
		if r := recover(); r != nil {
			texte, err = "", fmt.Errorf("unreadable audio: %v", r)
		}
	}()
	return m.Transcribe(ctx, audio)
}

// Close arrête la surveillance et ferme le modèle chargé. Une transcription en
// cours garde le modèle jusqu'à sa fin et le ferme elle-même : à l'arrêt du
// service, Close ne doit ni attendre une transcription de 40 s ni libérer des
// poids encore lus. Un second appel ne fait rien.
func (t *TranscripteurDiffere) Close() error {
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
	if t.actif == nil || t.enCours > 0 {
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

// silenceFinal est ajouté après l'audio reçu. Le vidage de golem (0,5 s) ne
// suffit pas quand l'enregistrement s'arrête net sur un mot : le tap qui
// termine l'enregistrement sur le téléphone, ou une synthèse sans silence
// final, et le dernier mot sortait coupé (« nouvelle versi »).
const silenceFinal = time.Second

// Bornes de l'audio accepté. Le téléphone envoie au plus 60 s.
const (
	frequenceMin = 8000
	frequenceMax = 192000
	dureeMax     = 10 * time.Minute
)

// verifierAudio refuse ce qu'aucune parole ne justifie. Une fréquence absurde
// (1 Hz) ferait rééchantillonner 100 Ko en des Go ; une durée démesurée
// occuperait la machine des heures.
func verifierAudio(valeurs, rate, channels int) error {
	if rate < frequenceMin || rate > frequenceMax {
		return fmt.Errorf("sample rate %d Hz out of bounds: expected %d to %d", rate, frequenceMin, frequenceMax)
	}
	if channels < 1 || valeurs/channels > int(dureeMax.Seconds())*rate {
		return fmt.Errorf("audio longer than %s", dureeMax)
	}
	return nil
}

func (b modeleSTT) Transcribe(ctx context.Context, audio []byte) (string, error) {
	samples, rate, channels, err := decode.Decode(bytes.NewReader(audio))
	if err != nil {
		return "", err
	}
	if err := verifierAudio(len(samples), rate, channels); err != nil {
		return "", err
	}
	mono := resample.To(resample.Mono(samples, channels), rate, stt.SampleRate)
	mono = append(mono, make([]float32, int(silenceFinal.Seconds()*stt.SampleRate))...)

	live := b.m.Stream(ctx)
	var sb strings.Builder
	fini := make(chan struct{})
	go func() {
		defer close(fini)
		for seg := range live.Text() {
			sb.WriteString(seg.Text)
		}
	}()
	// Par blocs d'une seconde : Live.Write ne regarde pas le contexte, et un
	// client qui annule (le bouton « annuler » du téléphone) laisserait sinon
	// tourner le calcul jusqu'au bout de l'audio.
	for debut := 0; debut < len(mono) && ctx.Err() == nil; debut += stt.SampleRate {
		live.Write(mono[debut:min(debut+stt.SampleRate, len(mono))])
	}
	if ctx.Err() != nil {
		_ = live.Close()
		<-fini
		return "", ctx.Err()
	}
	if err := live.Close(); err != nil {
		return "", err
	}
	<-fini
	if err := live.Err(); err != nil {
		return "", err
	}
	return strings.TrimSpace(sb.String()), nil
}

func (b modeleSTT) Close() error { return b.m.Close() }

// pasDeTranscription répond à qui demande un modèle que le service n'a pas.
const pasDeTranscription = `speech to text not configured: set -stt, GLADYSS_STT or "stt" in config.json, or -voxtral, GLADYSS_VOXTRAL or "voxtral" for the voxtral models`

// transcriptions implémente POST /v1/audio/transcriptions (multipart, champ
// "file"), à la manière de l'API OpenAI.
func transcriptions(t Transcriber) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if t == nil {
			respondError(w, http.StatusServiceUnavailable, pasDeTranscription)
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

		t := choisir(t, req.FormValue("model"))
		if t == nil {
			respondError(w, http.StatusServiceUnavailable, pasDeTranscription)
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

		if err := wavSain(audio); err != nil {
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

// wavSain refuse tout ce que les décodeurs de golem ne lisent pas sans
// risque. Seul le WAV passe : le décodeur FLAC alloue d'après l'en-tête
// (quelques Ko forgés épuisent la mémoire et tuent le service), celui du MP3
// panique sur des trames forgées. Et le lecteur WAV alloue la taille annoncée
// par chaque bloc : chacune doit donc tenir dans le fichier reçu.
func wavSain(audio []byte) error {
	if len(audio) < 12 || string(audio[:4]) != "RIFF" || string(audio[8:12]) != "WAVE" {
		return errors.New("unsupported audio: send a WAV file")
	}
	var fmtVu, dataVu bool
	for pos := 12; pos+8 <= len(audio); {
		id := string(audio[pos : pos+4])
		taille := int64(binary.LittleEndian.Uint32(audio[pos+4 : pos+8]))
		pos += 8
		if taille > int64(len(audio)-pos) {
			return fmt.Errorf("malformed WAV: chunk %q declares %d bytes, %d left in the file", id, taille, len(audio)-pos)
		}
		switch id {
		case "fmt ":
			fmtVu = true
		case "data":
			dataVu = true
		}
		pos += int(taille + taille%2)
	}
	// Tous les blocs sont vérifiés, pas seulement ceux d'avant data : le
	// lecteur de golem continue après.
	if !fmtVu || !dataVu {
		return errors.New("malformed WAV: no fmt and data chunks")
	}
	return nil
}
