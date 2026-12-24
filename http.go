package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ThiraSoft/gladyss/audio/autotune"
	"github.com/ThiraSoft/gladyss/synthese"
)

// maxTextSize borne le corps accepté par /say et /v1/audio/speech
// (~50 000 caractères, largement au-delà de ce qu'on veut écouter d'une traite).
const maxTextSize = 50 << 10

// settings porte les valeurs par défaut du service et son catalogue de voix.
// Partagé par /say et /v1/audio/speech, pour que les deux routes valident
// exactement les mêmes bornes.
type settings struct {
	defaultVoice string
	// knownVoices est un appel, pas une liste figée : le moteur paresseux ne
	// connaît son catalogue qu'après son premier réveil. Vide tant qu'il n'a
	// pas démarré, ce qui désactive la validation — comme avant son premier
	// démarrage, aucune voix n'est encore « connue ».
	knownVoices  func() []string
	defaultSpeed float64
	defaultPitch float64
	// defaultAutotune est l'autotune de la config, éteint ou non ; une requête
	// n'en change que ce qu'elle nomme.
	defaultAutotune autotune.Params
	// defaultEngine est le moteur des énoncés qui n'en nomment pas.
	defaultEngine string
	// qwenVoices liste les voix de Qwen3-TTS ; nil quand le moteur n'est pas
	// configuré. qwenVoice est sa voix par défaut.
	qwenVoices func() []string
	qwenVoice  string
	// prepare, quand il y en a un, charge avant d'accepter (cf. serverOptions).
	prepare func(synthese.Enonce) error
}

// preparer charge ce dont l'énoncé aura besoin. Une voix absente ou
// inutilisable est un 400 ; tout autre échec un 503 : le service est là, pas
// le moteur demandé.
func (s settings) preparer(w http.ResponseWriter, u synthese.Enonce) bool {
	if s.prepare == nil {
		return true
	}
	if err := s.prepare(u); err != nil {
		code := http.StatusServiceUnavailable
		var ev *synthese.ErreurVoix
		if errors.As(err, &ev) {
			code = http.StatusBadRequest
		}
		respondError(w, code, err.Error())
		return false
	}
	return true
}

// normalize nettoie le texte de l'énoncé, le complète avec les défauts du
// service, puis le valide.
//
// freeVoice remplace une voix inconnue par la voix par défaut au lieu de
// refuser la requête : les clients compatibles OpenAI envoient les noms de voix
// de leur fournisseur habituel, et les refuser les casserait tous. Sur /say,
// où la voix est choisie explicitement, une faute de frappe doit se voir : la
// route y passe false.
func (s settings) normalize(u synthese.Enonce, freeVoice bool) (synthese.Enonce, error) {
	// Le tokenizer du modèle ne connaît qu'une partie des caractères du
	// français : on ramène le texte dans son vocabulaire ici, au point de
	// passage commun aux deux routes, pour que /say et /v1/audio/speech
	// synthétisent exactement le même texte.
	u.Text = synthese.Clean(u.Text)
	if u.Text == "" {
		return u, errUnspeakableText
	}

	if !synthese.ValiderMoteur(u.Engine) {
		return u, textError(fmt.Sprintf("unknown engine %q — available engines: %s, %s",
			u.Engine, synthese.MoteurPocket, synthese.MoteurQwen))
	}
	if u.Engine == "" {
		u.Engine = s.defaultEngine
	}
	if u.Engine == "" {
		u.Engine = synthese.MoteurPocket
	}
	defaultVoice, knownVoices := s.defaultVoice, s.knownVoices
	if u.Engine == synthese.MoteurQwen {
		if s.qwenVoices == nil {
			return u, textError("engine qwen is not configured on this service")
		}
		defaultVoice, knownVoices = s.qwenVoice, s.qwenVoices
	}
	if u.Voice == "" {
		u.Voice = defaultVoice
	}
	if u.Speed == 0 {
		u.Speed = s.defaultSpeed
	}
	if u.Pitch == 0 {
		u.Pitch = s.defaultPitch
	}
	if u.Autotune == nil {
		at := s.defaultAutotune
		if u.Reglage != nil {
			at = u.Reglage.Apply(at)
		}
		u.Autotune, u.Reglage = &at, nil
	}
	if u.Autotune.Enabled {
		if err := u.Autotune.Validate(); err != nil {
			return u, textError(err.Error())
		}
	}

	if !synthese.ValiderVitesse(u.Speed) {
		return u, textError(fmt.Sprintf(
			"speed %v out of bounds: expected between %v and %v", u.Speed, synthese.SpeedMin, synthese.SpeedMax))
	}
	if !synthese.ValiderHauteur(u.Pitch) {
		return u, textError(fmt.Sprintf(
			"pitch %v out of bounds: expected between %v and %v", u.Pitch, synthese.PitchMin, synthese.PitchMax))
	}
	if known := knownVoices(); len(known) > 0 && !slices.Contains(known, u.Voice) {
		if !freeVoice {
			return u, textError(fmt.Sprintf(
				"unknown %s voice %q — available voices: %s", u.Engine, u.Voice, strings.Join(known, ", ")))
		}
		u.Voice = defaultVoice
	}

	for _, effect := range u.Effects {
		if _, known := synthese.FiltreEffet(effect.Name, 1.0); !known {
			return u, textError(fmt.Sprintf(
				"unknown effect %q — available effects: %s",
				effect.Name, strings.Join(synthese.Effets(), ", ")))
		}
		if !synthese.ValiderForce(effect.Force) {
			return u, textError(fmt.Sprintf(
				"force %v out of bounds for effect %q: expected between %v and %v",
				effect.Force, effect.Name, synthese.ForceMin, synthese.ForceMax))
		}
	}
	return u, nil
}

// newServer monte les routes. knownVoices sert à refuser tout de suite une voix
// invalide plutôt que de laisser le moteur échouer une fois l'énoncé en file ;
// une liste vide désactive la validation — notamment tant que le moteur
// paresseux n'a pas encore démarré. synth peut être nil : /v1/audio/speech
// répond alors 503, les routes de lecture restent servies.
func newServer(c *synthese.Controleur, synth Synthesizer, defaultVoice string, knownVoices func() []string, defaultSpeed, defaultPitch float64, stt Transcriber) http.Handler {
	return newServerAutotune(c, synth, defaultVoice, knownVoices, defaultSpeed, defaultPitch, autotuneOff(), stt)
}

// serverOptions est ce que newServer ne prend pas en arguments : l'autotune
// et le second moteur.
type serverOptions struct {
	autotune      autotune.Params
	defaultEngine string
	qwenVoices    func() []string // nil : pas de Qwen3-TTS
	qwenVoice     string
	// prepare charge ce dont un énoncé aura besoin avant qu'on l'accepte :
	// une carte pleine se dit à la requête. nil : rien à préparer.
	prepare func(synthese.Enonce) error
	// liberer rend la mémoire de Qwen3-TTS à la carte, faux s'il parle.
	liberer func() bool
	// libererVoxtral est la même chose pour Voxtral, sur la carte et sur le
	// processeur, faux s'il transcrit ; libererGemma pour la traduction.
	libererVoxtral func() bool
	libererGemma   func() bool
	traducteurs    traducteurs
}

// autotuneOff rend les réglages de Nova, effet éteint : l'autotune d'un
// service qui n'en a pas configuré.
func autotuneOff() autotune.Params {
	p := autotune.Nova()
	p.Enabled = false
	return p
}

// newServerAutotune est newServer avec l'autotune par défaut du service.
func newServerAutotune(c *synthese.Controleur, synth Synthesizer, defaultVoice string, knownVoices func() []string, defaultSpeed, defaultPitch float64, defaultAutotune autotune.Params, stt Transcriber) http.Handler {
	return newServerWith(c, synth, defaultVoice, knownVoices, defaultSpeed, defaultPitch, serverOptions{autotune: defaultAutotune}, stt)
}

func newServerWith(c *synthese.Controleur, synth Synthesizer, defaultVoice string, knownVoices func() []string, defaultSpeed, defaultPitch float64, o serverOptions, stt Transcriber) http.Handler {
	mux := http.NewServeMux()
	s := settings{
		defaultVoice:    defaultVoice,
		knownVoices:     knownVoices,
		defaultSpeed:    defaultSpeed,
		defaultPitch:    defaultPitch,
		defaultAutotune: o.autotune,
		defaultEngine:   o.defaultEngine,
		qwenVoices:      o.qwenVoices,
		qwenVoice:       o.qwenVoice,
		prepare:         o.prepare,
	}

	handleSay := func(w http.ResponseWriter, r *http.Request) {
		utterance, err := extractUtterance(r)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}

		utterance, err = s.normalize(utterance, false)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !s.preparer(w, utterance) {
			return
		}

		respondJSON(w, http.StatusAccepted, map[string]any{
			"position": c.Enqueue(utterance),
			"text":     utterance.Text,
			"voice":    utterance.Voice,
			"speed":    utterance.Speed,
			"pitch":    utterance.Pitch,
			"effects":  utterance.Effects,
			"autotune": utterance.Autotune,
			"engine":   utterance.Engine,
		})
	}
	mux.HandleFunc("/say", handleSay)
	mux.HandleFunc("/gladyss", handleSay)
	mux.HandleFunc("/say/stream", sayStream(c, s))

	// Synthèse compatible OpenAI : rend l'audio au client au lieu de le jouer.
	mux.HandleFunc("/v1/audio/speech", speech(synth, s))
	mux.HandleFunc("/v1/audio/transcriptions", transcriptions(stt))
	mux.HandleFunc("/v1/audio/transcriptions/stream", transcriptionsFlux(stt, o.traducteurs))
	mux.HandleFunc("POST /v1/audio/translations", traductionsAudio(stt, o.traducteurs))
	mux.HandleFunc("POST /v1/translations", traductions(o.traducteurs))

	mux.HandleFunc("/skip", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{"interrupted": c.Skip()})
	})

	mux.HandleFunc("/stop", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{"removed": c.Stop()})
	})

	mux.HandleFunc("/queue", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, c.Snapshot())
	})

	mux.HandleFunc("/voices", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{
			"default": defaultVoice,
			"voices":  knownVoices(),
			"speed":   defaultSpeed,
			"pitch":   defaultPitch,
		})
	})

	mux.HandleFunc("/effects", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{
			"effects":   synthese.Effets(),
			"force_min": synthese.ForceMin,
			"force_max": synthese.ForceMax,
		})
	})

	// La mémoire de la carte tout de suite, sans attendre l'inactivité. Le
	// prochain énoncé qui demande Qwen le recharge.
	mux.HandleFunc("POST /engines/qwen/unload", func(w http.ResponseWriter, r *http.Request) {
		if o.liberer != nil && !o.liberer() {
			respondError(w, http.StatusConflict, "the engine is speaking")
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"unloaded": true})
	})

	mux.HandleFunc("POST /engines/voxtral/unload", func(w http.ResponseWriter, r *http.Request) {
		if o.libererVoxtral != nil && !o.libererVoxtral() {
			respondError(w, http.StatusConflict, "the model is transcribing")
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"unloaded": true})
	})

	mux.HandleFunc("POST /engines/gemma/unload", func(w http.ResponseWriter, r *http.Request) {
		if o.libererGemma != nil && !o.libererGemma() {
			respondError(w, http.StatusConflict, "the model is translating")
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"unloaded": true})
	})

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})

	return mux
}

// extractOptions lit les réglages portés par les paramètres de requête. Ils
// sont les mêmes pour /say et pour /say/stream, où ils valent pour tout le
// flux : c'est la seule forme qu'un corps versé au fil de l'eau laisse encore
// disponible.
func extractOptions(r *http.Request) (synthese.Enonce, error) {
	q := r.URL.Query()
	u := synthese.Enonce{Voice: strings.TrimSpace(q.Get("voice")), Engine: strings.TrimSpace(q.Get("engine"))}

	if raw := strings.TrimSpace(q.Get("speed")); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return u, textError(fmt.Sprintf("unreadable speed: %q", raw))
		}
		u.Speed = v
	}
	if raw := strings.TrimSpace(q.Get("pitch")); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return u, textError(fmt.Sprintf("unreadable pitch: %q", raw))
		}
		u.Pitch = v
	}

	// ?fx=robot,vibrato — raccourci en ligne de commande, force nominale.
	if raw := strings.TrimSpace(q.Get("fx")); raw != "" {
		for _, name := range strings.Split(raw, ",") {
			if name = strings.TrimSpace(name); name != "" {
				u.Effects = append(u.Effects, synthese.Effect{Name: name})
			}
		}
	}

	// ?force=0.6 donne cette force à tous les effets de ?fx=. Une force par
	// effet reste possible, mais par le corps JSON : la ligne de commande n'en
	// demande jamais tant. Sans ?fx=, le paramètre ne s'applique à rien et est
	// ignoré plutôt que refusé — c'est une valeur par défaut, pas un ordre.
	if raw := strings.TrimSpace(q.Get("force")); raw != "" {
		force, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return u, textError(fmt.Sprintf("unreadable force: %q", raw))
		}
		for i := range u.Effects {
			u.Effects[i].Force = force
		}
	}

	// ?autotune=on|off allume ou éteint l'autotune avec les réglages du
	// service ; le détail des réglages passe par le corps JSON.
	if raw := strings.TrimSpace(q.Get("autotune")); raw != "" {
		o, err := autotune.ParseSwitch(raw)
		if err != nil {
			return u, textError(err.Error())
		}
		u.Reglage = &o
	}
	return u, nil
}

// extractUtterance accepte le texte et la voix sous trois formes, de la plus
// pratique en curl à la plus structurée : paramètres de requête, corps brut,
// ou corps JSON {"text":"…","voice":"…"}.
func extractUtterance(r *http.Request) (synthese.Enonce, error) {
	u, err := extractOptions(r)
	if err != nil {
		return u, err
	}

	if raw := r.URL.Query().Get("text"); strings.TrimSpace(raw) != "" {
		u.Text = strings.TrimSpace(raw)
		return u, nil
	}

	body, readErr := io.ReadAll(io.LimitReader(r.Body, maxTextSize))
	if readErr != nil {
		return u, errUnreadableText
	}

	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var payload struct {
			Text     string             `json:"text"`
			Voice    string             `json:"voice"`
			Speed    float64            `json:"speed"`
			Pitch    float64            `json:"pitch"`
			Effects  []synthese.Effect  `json:"effects"`
			Autotune *autotune.Override `json:"autotune"`
			Engine   string             `json:"engine"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			var ae *autotune.Error
			if errors.As(err, &ae) {
				return u, textError(err.Error())
			}
			return u, errInvalidJSON
		}
		if v := strings.TrimSpace(payload.Voice); v != "" {
			u.Voice = v // le corps l'emporte sur le paramètre de requête
		}
		if payload.Speed != 0 {
			u.Speed = payload.Speed
		}
		if payload.Pitch != 0 {
			u.Pitch = payload.Pitch
		}
		if len(payload.Effects) > 0 {
			u.Effects = payload.Effects // le corps l'emporte sur ?fx=
		}
		if payload.Autotune != nil {
			u.Reglage = payload.Autotune
		}
		if e := strings.TrimSpace(payload.Engine); e != "" {
			u.Engine = e
		}
		if text := strings.TrimSpace(payload.Text); text != "" {
			u.Text = text
			return u, nil
		}
		return u, errEmptyText
	}

	if text := strings.TrimSpace(string(body)); text != "" {
		u.Text = text
		return u, nil
	}
	return u, errEmptyText
}

type textError string

func (e textError) Error() string { return string(e) }

const (
	errEmptyText      = textError("no text provided: use ?text=…, a raw body, or {\"text\":\"…\"}")
	errUnreadableText = textError("unreadable request body")
	errInvalidJSON    = textError("invalid JSON body")
	// Cas limite d'un texte fait des seuls caractères muets (apostrophes,
	// guillemets, puces) : il n'en reste rien à prononcer, et l'énoncé vide
	// traverserait la file jusqu'au daemon.
	errUnspeakableText = textError("empty text: nothing left to speak after cleanup")
)

func respondJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}

func respondError(w http.ResponseWriter, code int, message string) {
	respondJSON(w, code, map[string]string{"error": message})
}
