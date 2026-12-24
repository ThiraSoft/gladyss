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

// TranscripteurDiffere est un modèle de transcription chargé à la demande.
type TranscripteurDiffere struct{ *differe[modele] }

func nouveauTranscripteur(ouvrir func() (modele, error), idleTimeout time.Duration) *TranscripteurDiffere {
	return &TranscripteurDiffere{nouveauDiffere(ouvrir, idleTimeout)}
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
func transcriptions(t Transcriber) http.HandlerFunc { return transcrireFichier(t, nil) }

// traductionsAudio implémente POST /v1/audio/translations : la même chose,
// puis le texte traduit (traduction.go). Le texte d'origine est dans "source".
func traductionsAudio(t Transcriber, trads traducteurs) http.HandlerFunc {
	return transcrireFichier(t, func(w http.ResponseWriter, req *http.Request) func(string) {
		d, tr, ok := trads.demande(w, req.FormValue)
		if !ok {
			return nil
		}
		return func(source string) { repondreTraduction(w, req, tr, d, source, true) }
	})
}

// transcrireFichier transcrit le fichier d'une requête. suite, si elle est
// donnée, lit le reste de la requête avant la transcription et rend de quoi
// répondre avec le texte, ou nil si elle a déjà répondu une erreur.
func transcrireFichier(t Transcriber, suite func(http.ResponseWriter, *http.Request) func(string)) http.HandlerFunc {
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

		repondre := func(text string) { respondJSON(w, http.StatusOK, map[string]string{"text": text}) }
		if suite != nil {
			if repondre = suite(w, req); repondre == nil {
				return
			}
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
		repondre(text)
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
