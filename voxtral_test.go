package main

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fauxNomme répond son nom, en fichier comme en direct.
type fauxNomme string

func (f fauxNomme) Transcribe(context.Context, []byte) (string, error) { return string(f), nil }
func (f fauxNomme) TranscribeStream(_ context.Context, pcm io.Reader, segment func(string, float64)) (string, error) {
	_, err := io.Copy(io.Discard, pcm)
	segment(string(f), 0)
	return string(f), err
}

// Le modèle se choisit par son nom ; sans nom ou avec un nom d'ailleurs, rien
// ne change pour les clients d'avant.
func TestChoixDuModele(t *testing.T) {
	tous := transcripteurs{fauxNomme("kyutai"), map[string]Transcriber{
		modeleVoxtral: fauxNomme("carte"), modeleVoxtralCPU: fauxNomme("processeur"),
	}}
	h := newServer(nil, nil, "estelle", func() []string { return nil }, 1.0, 1.0, tous)
	for model, attendu := range map[string]string{
		"": "kyutai", modeleKyutai: "kyutai", "stt": "kyutai", "whisper-1": "kyutai", "voxtral": "carte", "voxtral-cpu": "processeur",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions/stream?model="+model, strings.NewReader("xx")))
		if !strings.Contains(rec.Body.String(), `"final":"`+attendu+`"`) {
			t.Errorf("en direct, model=%q : %s", model, rec.Body)
		}
		if got := choisir(tous, model); got != Transcriber(fauxNomme(attendu)) {
			t.Errorf("model=%q donne %v", model, got)
		}
	}
	// Un modèle demandé et pas configuré se dit, il n'est pas remplacé.
	seul := newServer(nil, nil, "estelle", func() []string { return nil }, 1.0, 1.0, transcripteurs{nil, map[string]Transcriber{modeleVoxtral: fauxNomme("carte")}})
	for _, model := range []string{"", "voxtral-cpu"} {
		rec := httptest.NewRecorder()
		seul.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions/stream?model="+model, strings.NewReader("xx")))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("model=%q sans modèle : %d", model, rec.Code)
		}
	}
}

func TestDecharger(t *testing.T) {
	var c compteurs
	tr := nouveauTranscripteur(fabrique(&c, 0), time.Hour)
	defer tr.Close()
	if !tr.Decharger() {
		t.Error("rien de chargé, et le déchargement est refusé")
	}
	if _, err := tr.prendre(); err != nil {
		t.Fatal(err)
	}
	if tr.Decharger() {
		t.Error("déchargé pendant une transcription")
	}
	tr.rendre()
	if !tr.Decharger() || tr.actif != nil {
		t.Error("toujours chargé")
	}
}

func TestTousLesCoeurs(t *testing.T) {
	t.Setenv("GOMAXPROCS", "")
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	a, b := tousLesCoeurs(), tousLesCoeurs()
	a()
	if n := runtime.GOMAXPROCS(0); n != runtime.NumCPU() {
		t.Errorf("%d cœurs pendant qu'une transcription tourne encore", n)
	}
	b()
	if n := runtime.GOMAXPROCS(0); n != 2 {
		t.Errorf("%d cœurs après, 2 avant", n)
	}
}

// Le vrai modèle, quand on le donne : un silence se transcrit en rien, et un
// client qui part libère le modèle.
func TestVoxtralVrai(t *testing.T) {
	fichier := os.Getenv("GLADYSS_TEST_VOXTRAL")
	if fichier == "" {
		t.Skip("GLADYSS_TEST_VOXTRAL n'est pas défini")
	}
	tr := NouveauVoxtral(fichier, true, time.Hour)
	defer tr.Close()
	bruit := make([]byte, 48000)
	for i := 0; i < len(bruit); i += 2 {
		v := int16(20 * math.Sin(float64(i)))
		bruit[i], bruit[i+1] = byte(v), byte(v>>8)
	}
	if texte, err := tr.TranscribeStream(context.Background(), bytes.NewReader(bruit), func(string, float64) {}); err != nil || texte != "" {
		t.Errorf("un presque silence donne %q, %v", texte, err)
	}
	ctx, partir := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	go func() {
		pw.Write(bruit)
		partir()
		pw.CloseWithError(context.Canceled)
	}()
	debut := time.Now()
	if _, err := tr.TranscribeStream(ctx, pr, func(string, float64) {}); err == nil {
		t.Error("un client parti ne se dit pas")
	}
	if d := time.Since(debut); d > 2*time.Second {
		t.Errorf("%s pour lâcher le modèle", d)
	}
	if !tr.Decharger() {
		t.Error("le modèle est encore pris")
	}
}
