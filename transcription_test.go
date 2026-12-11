package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// wavMinimal passe le contrôle de format du handler ; le faux transcripteur
// n'en lit pas plus.
var wavMinimal = string(wav(16000, 10))

type fauxTranscripteur struct {
	texte string
	err   error
	recu  []byte
}

func (f *fauxTranscripteur) Transcribe(_ context.Context, a []byte) (string, error) {
	f.recu = a
	return f.texte, f.err
}

// formulaire construit un corps multipart. fichier nil : pas de champ "file".
func formulaire(t *testing.T, fichier []byte) (*bytes.Buffer, string) {
	t.Helper()
	var corps bytes.Buffer
	mw := multipart.NewWriter(&corps)
	if fichier != nil {
		fw, err := mw.CreateFormFile("file", "audio.wav")
		if err != nil {
			t.Fatal(err)
		}
		fw.Write(fichier)
	}
	mw.WriteField("model", "stt")
	mw.Close()
	return &corps, mw.FormDataContentType()
}

func envoyer(t *testing.T, h http.Handler, corps *bytes.Buffer, typ string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", corps)
	req.Header.Set("Content-Type", typ)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func texteRendu(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var r struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || r.Text == nil {
		t.Fatalf("réponse sans champ text: %v — corps: %s", err, rec.Body)
	}
	return *r.Text
}

func TestTranscriptionsRendLeTexte(t *testing.T) {
	f := &fauxTranscripteur{texte: "bonjour"}
	audio := wav(16000, 100)
	corps, typ := formulaire(t, audio)
	rec := envoyer(t, transcriptions(f), corps, typ)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 — corps: %s", rec.Code, rec.Body)
	}
	if got := texteRendu(t, rec); got != "bonjour" {
		t.Errorf("text = %q, want bonjour", got)
	}
	if !bytes.Equal(f.recu, audio) {
		t.Errorf("audio reçu = %q, want %q", f.recu, audio)
	}
}

func TestTranscriptionsSansModele(t *testing.T) {
	corps, typ := formulaire(t, []byte(wavMinimal))
	rec := envoyer(t, transcriptions(nil), corps, typ)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "speech to text not configured") {
		t.Errorf("corps = %s", rec.Body)
	}
}

func TestTranscriptionsSansFichier(t *testing.T) {
	corps, typ := formulaire(t, nil)
	rec := envoyer(t, transcriptions(&fauxTranscripteur{}), corps, typ)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "missing file") {
		t.Errorf("corps = %s", rec.Body)
	}
}

func TestTranscriptionsAudioIllisible(t *testing.T) {
	corps, typ := formulaire(t, []byte(wavMinimal))
	rec := envoyer(t, transcriptions(&fauxTranscripteur{err: errors.New("bad wav")}), corps, typ)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "bad wav") {
		t.Errorf("corps = %s", rec.Body)
	}
}

func TestTranscriptionsSilence(t *testing.T) {
	corps, typ := formulaire(t, []byte(wavMinimal))
	rec := envoyer(t, transcriptions(&fauxTranscripteur{texte: ""}), corps, typ)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 — corps: %s", rec.Code, rec.Body)
	}
	if got := texteRendu(t, rec); got != "" {
		t.Errorf("text = %q, want vide", got)
	}
}

func TestTranscriptionsTropGros(t *testing.T) {
	corps, typ := formulaire(t, make([]byte, 33<<20))
	rec := envoyer(t, transcriptions(&fauxTranscripteur{}), corps, typ)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("code = %d, want 413 — corps: %s", rec.Code, rec.Body)
	}
}

func TestTranscriptionsMethode(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/v1/audio/transcriptions", nil)
	rec := httptest.NewRecorder()
	transcriptions(&fauxTranscripteur{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("code = %d, want 405", rec.Code)
	}
}

func TestTranscriptionsMonteeDansLeServeur(t *testing.T) {
	f := &fauxTranscripteur{texte: "monté"}
	h := newServer(nil, nil, "estelle", func() []string { return nil }, 1.0, 1.0, f)
	corps, typ := formulaire(t, []byte(wavMinimal))
	rec := envoyer(t, h, corps, typ)
	if rec.Code != http.StatusOK || texteRendu(t, rec) != "monté" {
		t.Fatalf("code = %d — corps: %s", rec.Code, rec.Body)
	}
}

// fauxModele compte ses ouvertures et fermetures ; duree fait durer chaque
// transcription.
type fauxModele struct {
	duree   time.Duration
	fermes  *atomic.Int32
	enCours *atomic.Int32
	// fermeEnCours passe à vrai si Close arrive pendant une transcription.
	fermeEnCours *atomic.Bool
}

func (m fauxModele) Transcribe(_ context.Context, _ []byte) (string, error) {
	m.enCours.Add(1)
	time.Sleep(m.duree)
	m.enCours.Add(-1)
	return "ok", nil
}

func (m fauxModele) Close() error {
	if m.enCours.Load() > 0 {
		m.fermeEnCours.Store(true)
	}
	m.fermes.Add(1)
	return nil
}

type compteurs struct {
	ouverts, fermes, enCours atomic.Int32
	fermeEnCours             atomic.Bool
}

func fabrique(c *compteurs, duree time.Duration) func() (modele, error) {
	return func() (modele, error) {
		c.ouverts.Add(1)
		time.Sleep(10 * time.Millisecond) // le chargement prend du temps
		return fauxModele{duree: duree, fermes: &c.fermes, enCours: &c.enCours, fermeEnCours: &c.fermeEnCours}, nil
	}
}

func TestTranscripteurChargeUneFois(t *testing.T) {
	var c compteurs
	tr := nouveauTranscripteur(fabrique(&c, 0), time.Hour)
	defer tr.Close()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tr.Transcribe(context.Background(), []byte("x")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := c.ouverts.Load(); n != 1 {
		t.Fatalf("modèle ouvert %d fois, want 1", n)
	}
}

func TestTranscripteurDecharge(t *testing.T) {
	var c compteurs
	tr := nouveauTranscripteur(fabrique(&c, 0), 20*time.Millisecond)
	defer tr.Close()

	if _, err := tr.Transcribe(context.Background(), []byte("x")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := c.fermes.Load(); n != 1 {
		t.Fatalf("modèle fermé %d fois après inactivité, want 1", n)
	}
	if _, err := tr.Transcribe(context.Background(), []byte("x")); err != nil {
		t.Fatal(err)
	}
	if n := c.ouverts.Load(); n != 2 {
		t.Fatalf("modèle ouvert %d fois, want 2 (rouvert après déchargement)", n)
	}
}

func TestTranscripteurPasDechargeEnCours(t *testing.T) {
	var c compteurs
	tr := nouveauTranscripteur(fabrique(&c, 60*time.Millisecond), 20*time.Millisecond)
	defer tr.Close()

	if _, err := tr.Transcribe(context.Background(), []byte("x")); err != nil {
		t.Fatal(err)
	}
	if c.fermeEnCours.Load() {
		t.Fatal("modèle fermé pendant une transcription")
	}
}

func TestTranscripteurErreurDOuverture(t *testing.T) {
	tr := nouveauTranscripteur(func() (modele, error) { return nil, errors.New("pas de poids") }, time.Hour)
	defer tr.Close()
	if _, err := tr.Transcribe(context.Background(), []byte("x")); err == nil || !strings.Contains(err.Error(), "pas de poids") {
		t.Fatalf("err = %v, want l'erreur d'ouverture", err)
	}
}

// Un modèle qui ne se charge pas n'est pas la faute du client : 503, pas 400.
func TestTranscriptionsModeleNeSeChargePas(t *testing.T) {
	tr := nouveauTranscripteur(func() (modele, error) { return nil, errors.New("pas de poids") }, time.Hour)
	defer tr.Close()
	corps, typ := formulaire(t, []byte(wavMinimal))
	rec := envoyer(t, transcriptions(tr), corps, typ)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 — corps: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "pas de poids") {
		t.Errorf("corps = %s", rec.Body)
	}
}

// Un enregistrement coupé net sur un mot (le tap du téléphone, ou la synthèse
// qui finit sans silence) : le dernier mot doit sortir quand même. Le vidage
// de golem (0,5 s de silence) ne suffit pas, gladyss en ajoute.
// Avec le vrai modèle : passé si GLADYSS_STT ne désigne pas son répertoire.
func TestTranscriptionGardeLeDernierMot(t *testing.T) {
	dir := os.Getenv("GLADYSS_STT")
	if dir == "" {
		t.Skip("GLADYSS_STT non défini : pas de modèle de transcription")
	}
	audio, err := os.ReadFile("testdata/fin-abrupte.wav")
	if err != nil {
		t.Fatal(err)
	}
	tr := NouveauTranscripteurDiffere(dir, 0)
	defer tr.Close()
	texte, err := tr.Transcribe(context.Background(), audio)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.TrimRight(texte, ". "), "nouvelle version") {
		t.Fatalf("fin perdue : %q", texte)
	}
}

// Close pendant une transcription (arrêt du service) : le modèle n'est fermé
// qu'à la fin de celle-ci, et une demande arrivée après Close est refusée sans
// rouvrir de modèle.
func TestTranscripteurCloseAttendLaFin(t *testing.T) {
	var c compteurs
	tr := nouveauTranscripteur(fabrique(&c, 80*time.Millisecond), time.Hour)

	fini := make(chan error, 1)
	go func() {
		_, err := tr.Transcribe(context.Background(), []byte("x"))
		fini <- err
	}()
	time.Sleep(40 * time.Millisecond) // chargement fait, transcription en cours
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-fini; err != nil {
		t.Fatalf("transcription en cours: %v", err)
	}
	if c.fermeEnCours.Load() {
		t.Fatal("modèle fermé pendant une transcription")
	}
	if n := c.fermes.Load(); n != 1 {
		t.Fatalf("modèle fermé %d fois, want 1 à la fin de la transcription", n)
	}
	if _, err := tr.Transcribe(context.Background(), []byte("x")); err == nil {
		t.Fatal("Transcribe après Close a réussi")
	}
	if n := c.ouverts.Load(); n != 1 {
		t.Fatalf("modèle ouvert %d fois, want 1 (pas de réouverture après Close)", n)
	}
	if err := tr.Close(); err != nil { // second appel sans panique
		t.Fatal(err)
	}
}

// Un client qui annule (le bouton « annuler » du téléphone) doit arrêter le
// calcul, pas le laisser tourner jusqu'au bout de l'audio.
func TestTranscriptionAnnuleeSArrete(t *testing.T) {
	dir := os.Getenv("GLADYSS_STT")
	if dir == "" {
		t.Skip("GLADYSS_STT non défini : pas de modèle de transcription")
	}
	audio, err := os.ReadFile("testdata/fin-abrupte.wav")
	if err != nil {
		t.Fatal(err)
	}
	tr := NouveauTranscripteurDiffere(dir, 0)
	defer tr.Close()
	if _, err := tr.Transcribe(context.Background(), []byte{}); err == nil {
		t.Log("audio vide accepté") // charge le modèle hors chrono
	}
	ctx, annuler := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer annuler()
	debut := time.Now()
	tr.Transcribe(ctx, audio)
	// Sans annulation, cet audio prend ~9 s (~36 s sous -race). Annulé, il
	// reste au plus le bloc d'une seconde en cours (~1 s, ~4 s sous -race).
	if d := time.Since(debut); d > 5*time.Second {
		t.Fatalf("transcription annulée à 0,3 s mais rendue après %s", d)
	}
}

// Seul le WAV est accepté : le décodeur FLAC de golem alloue d'après l'en-tête
// (un fichier forgé de quelques Ko épuise la mémoire et tue le service), le
// MP3 panique sur des trames forgées. Refusé avant tout chargement du modèle.
func TestTranscriptionsRefuseCeQuiNEstPasDuWAV(t *testing.T) {
	for _, contenu := range []string{"fLaC\x00\x00\x00\x22", "ID3\x04\x00", "\xff\xfb\x90\x00", ""} {
		f := &fauxTranscripteur{texte: "non"}
		corps, typ := formulaire(t, []byte(contenu))
		rec := envoyer(t, transcriptions(f), corps, typ)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "WAV") {
			t.Errorf("%q: code = %d, corps %s ; want 400 qui parle de WAV", contenu, rec.Code, rec.Body)
		}
		if f.recu != nil {
			t.Errorf("%q: transmis au transcripteur", contenu)
		}
	}
}

// Une panique dans le modèle (décodeur) devient une erreur, et le compteur des
// transcriptions en cours redescend : sinon le modèle ne serait plus jamais
// déchargé ni fermé.
func TestTranscripteurPaniqueNeBloquePasLeModele(t *testing.T) {
	var fermes atomic.Int32
	tr := nouveauTranscripteur(func() (modele, error) { return modelePaniquant{&fermes}, nil }, 20*time.Millisecond)
	defer tr.Close()
	if _, err := tr.Transcribe(context.Background(), []byte("x")); err == nil {
		t.Fatal("une panique doit rendre une erreur")
	}
	time.Sleep(100 * time.Millisecond)
	if fermes.Load() != 1 {
		t.Fatal("modèle jamais déchargé après une panique")
	}
}

type modelePaniquant struct{ fermes *atomic.Int32 }

func (modelePaniquant) Transcribe(context.Context, []byte) (string, error) {
	panic("index out of range [38] with length 38")
}
func (m modelePaniquant) Close() error { m.fermes.Add(1); return nil }

// wav fabrique un WAV mono 16 bits de n échantillons nuls à la fréquence donnée.
func wav(frequence, n int) []byte {
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	le(uint32(36 + 2*n))
	b.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1))
	le(uint16(1))
	le(uint32(frequence))
	le(uint32(frequence * 2))
	le(uint16(2))
	le(uint16(16))
	b.WriteString("data")
	le(uint32(2 * n))
	b.Write(make([]byte, 2*n))
	return b.Bytes()
}

// Une fréquence absurde ferait rééchantillonner 100 Ko en des Go, une durée
// démesurée occuperait le processeur des heures : refusées avant le modèle
// (modeleSTT sans modèle chargé ne doit pas y arriver).
func TestModeleSTTRefuseLesAudiosDemesures(t *testing.T) {
	for nom, audio := range map[string][]byte{
		"1 Hz":       wav(1, 50000),
		"11 minutes": wav(8000, 11*60*8000),
	} {
		_, err := modeleSTT{}.Transcribe(context.Background(), audio)
		if err == nil {
			t.Errorf("%s: accepté", nom)
		}
	}
}

// Le lecteur WAV de golem alloue la taille annoncée par chaque bloc : un
// en-tête forgé (data de 3,5 Go dans un fichier de 100 octets) épuise la
// mémoire. Refusé par le handler avant tout décodage.
func TestTranscriptionsRefuseUnWAVAuxTaillesFausses(t *testing.T) {
	faux := wav(16000, 10)
	binary.LittleEndian.PutUint32(faux[40:], 0xd2000000) // taille du bloc data
	f := &fauxTranscripteur{texte: "non"}
	corps, typ := formulaire(t, faux)
	rec := envoyer(t, transcriptions(f), corps, typ)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 — corps: %s", rec.Code, rec.Body)
	}
	if f.recu != nil {
		t.Fatal("transmis au transcripteur")
	}
	// Un WAV honnête passe.
	f = &fauxTranscripteur{texte: "oui"}
	corps, typ = formulaire(t, wav(16000, 10))
	if rec := envoyer(t, transcriptions(f), corps, typ); rec.Code != http.StatusOK {
		t.Fatalf("WAV valide refusé: %d %s", rec.Code, rec.Body)
	}
}
