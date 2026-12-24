// Commande gladyss : service HTTP local de synthèse vocale française.
//
// Le texte envoyé sur /say ou /gladyss est mis en file et lu à voix haute sur les
// haut-parleurs de la machine, un énoncé à la fois. La synthèse tourne
// entièrement en local via Kyutai Pocket TTS ; aucune donnée ne sort.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/ThiraSoft/gladyss/audio/autotune"
	"github.com/ThiraSoft/gladyss/synthese"
	"github.com/ThiraSoft/golem/qwen3tts"
)

// defaultEOSThreshold règle la détection de fin de parole du modèle. La bibliothèque
// pocket_tts utilise -4,0, qui déclenche la fin dès ~2 % de probabilité : sur une
// phrase courte, le modèle s'arrête en pleine syllabe une fois sur deux
// (« Mais je sais pas » coupé à « Mais je s »). À 0,0 il faut une vraie majorité
// pour conclure, et la durée d'une phrase de quatre mots converge sur sa valeur
// réelle. Au-delà, le modèle rallonge au contraire ses énoncés. Cf. README.
const defaultEOSThreshold = 0.0

// userConfig porte la configuration optionnelle définie dans
// ~/.config/gladyss/config.json.
type userConfig struct {
	Addr         string   `json:"addr"`
	Voice        string   `json:"voice"`
	Speed        *float64 `json:"speed"`
	Pitch        *float64 `json:"pitch"`
	EOSThreshold *float64 `json:"eos_threshold"`
	IdleTimeout  string   `json:"idle_timeout"`
	Player       string   `json:"player"`
	Converter    string   `json:"converter"`
	STT          string   `json:"stt"`
	// Voxtral est le fichier GGUF de Voxtral Realtime, le second modèle de
	// transcription (cf. voxtral.go).
	Voxtral string `json:"voxtral"`
	// Gemma est le fichier GGUF du modèle qui traduit (cf. traduction.go).
	Gemma string `json:"gemma"`
	// Autotune : true, false ou un objet de réglages posés sur ceux de Nova
	// (cf. audio/autotune.Override). Absent : éteint.
	Autotune *autotune.Override `json:"autotune"`
	// Engine est le moteur par défaut : pocket (le défaut) ou qwen.
	Engine string `json:"engine"`
	// QwenVoice est la voix par défaut de Qwen3-TTS, QwenVoices le
	// répertoire de ses voix (voix/qwen par défaut), QwenModel celui du
	// checkpoint (le cache Hugging Face par défaut).
	QwenVoice  string `json:"qwen_voice"`
	QwenVoices string `json:"qwen_voices"`
	QwenModel  string `json:"qwen_model"`
}

func loadUserConfig() userConfig {
	home, err := os.UserHomeDir()
	if err != nil {
		return userConfig{}
	}
	p := filepath.Join(home, ".config", "gladyss", "config.json")
	if data, err := os.ReadFile(p); err == nil {
		var cfg userConfig
		if err := json.Unmarshal(data, &cfg); err == nil {
			return cfg
		} else {
			log.Printf("%s ignored: %v", p, err)
		}
	}
	return userConfig{}
}

// modeleInstalle est le chemin d'un modèle qu'install.sh a téléchargé, vide
// s'il n'y est pas.
func modeleInstalle(nom string) string {
	dossier := os.Getenv("XDG_DATA_HOME")
	if dossier == "" {
		dossier = filepath.Join(os.Getenv("HOME"), ".local", "share")
	}
	chemin := filepath.Join(dossier, "gladyss", "modeles", nom)
	if _, err := os.Stat(chemin); err != nil {
		return ""
	}
	return chemin
}

func main() {
	cfg := loadUserConfig()

	defAddr := "127.0.0.1:8420"
	if cfg.Addr != "" {
		defAddr = cfg.Addr
	}
	if v := os.Getenv("GLADYSS_ADDR"); v != "" {
		defAddr = v
	}

	defVoice := "estelle"
	if cfg.Voice != "" {
		defVoice = cfg.Voice
	}
	if v := os.Getenv("GLADYSS_DEFAULT_VOICE"); v != "" {
		defVoice = v
	} else if v := os.Getenv("GLADYSS_VOICE"); v != "" {
		defVoice = v
	}

	defSpeed := 1.0
	if cfg.Speed != nil {
		defSpeed = *cfg.Speed
	}
	if v := os.Getenv("GLADYSS_SPEED"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			defSpeed = f
		}
	}

	defPitch := 1.0
	if cfg.Pitch != nil {
		defPitch = *cfg.Pitch
	}
	if v := os.Getenv("GLADYSS_PITCH"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			defPitch = f
		}
	}

	defEOS := defaultEOSThreshold
	if cfg.EOSThreshold != nil {
		defEOS = *cfg.EOSThreshold
	}
	if v := os.Getenv("GLADYSS_EOS_THRESHOLD"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			defEOS = f
		}
	}

	defIdleTimeout := 30 * time.Minute
	if cfg.IdleTimeout != "" {
		if d, err := time.ParseDuration(cfg.IdleTimeout); err == nil {
			defIdleTimeout = d
		}
	}

	defPlayer := "ffplay"
	if cfg.Player != "" {
		defPlayer = cfg.Player
	}
	defConverter := "ffmpeg"
	if cfg.Converter != "" {
		defConverter = cfg.Converter
	}

	defSTT := cfg.STT
	if v := os.Getenv("GLADYSS_STT"); v != "" {
		defSTT = v
	}

	defVoxtral := cmp.Or(cfg.Voxtral, modeleInstalle("Voxtral-Mini-4B-Realtime-2602-Q4_K_M.gguf"))
	if v := os.Getenv("GLADYSS_VOXTRAL"); v != "" {
		defVoxtral = v
	}

	defGemma := cmp.Or(cfg.Gemma, modeleInstalle("gemma-4-E2B-it-QAT-Q4_0.gguf"))
	if v := os.Getenv("GLADYSS_GEMMA"); v != "" {
		defGemma = v
	}

	defAutotune := autotuneOff()
	if cfg.Autotune != nil {
		defAutotune = cfg.Autotune.Apply(defAutotune)
	}

	defEngine := synthese.MoteurPocket
	if cfg.Engine != "" {
		defEngine = cfg.Engine
	}
	defQwenVoice := "nova"
	if cfg.QwenVoice != "" {
		defQwenVoice = cfg.QwenVoice
	}

	addr := flag.String("addr", defAddr, "listen address")
	voice := flag.String("voice", defVoice, "voice: the 26 from the Pocket TTS catalog or a cloned voice from voix/ (see README)")
	player := flag.String("player", defPlayer, "audio player receiving PCM on stdin")
	converter := flag.String("converter", defConverter, "converter applying filters outside playback (/v1/audio/speech)")
	speed := flag.Float64("speed", defSpeed, "default speech rate (0.5 to 3.0)")
	pitch := flag.Float64("pitch", defPitch, "default voice pitch (0.5 to 2.0)")
	eosThreshold := flag.Float64("eos-threshold", defEOS,
		"model end-of-speech detection threshold: higher means it keeps going longer (see README)")
	idleTimeout := flag.Duration("idle-timeout", defIdleTimeout,
		"idle delay before the model is unloaded (0 to never unload)")
	sttDir := flag.String("stt", defSTT,
		"speech to text model directory (Kyutai stt-1b-en_fr); empty disables /v1/audio/transcriptions")
	voxtralFile := flag.String("voxtral", defVoxtral,
		"Voxtral Mini 4B Realtime GGUF file, for the transcription models voxtral (Vulkan card) and voxtral-cpu; empty disables both")
	gemmaFile := flag.String("gemma", defGemma,
		"chat model GGUF file (Gemma 4 E2B) that translates between French and English, as gemma (Vulkan card) and gemma-cpu; empty disables translation")
	engineName := flag.String("engine", defEngine, "default synthesis engine: pocket (Pocket TTS, processor) or qwen (Qwen3-TTS, Vulkan card)")
	qwenVoice := flag.String("qwen-voice", defQwenVoice, "default Qwen3-TTS voice, from the qwen voices directory")
	autotuneOn := flag.Bool("autotune", defAutotune.Enabled,
		"autotune every utterance by default (settings from the config file, Nova's otherwise); a request can still turn it off")
	installerVoix := flag.Bool("installer-voix", false,
		"télécharge les poids Pocket TTS manquants dans le cache Hugging Face, puis sort")
	flag.Parse()

	coeurs, nice := reglerProcesseur()
	log.Printf("synthesis on %d cores, nice %d", coeurs, nice)

	// --installer-voix ne fait que garantir le cache : pas de service, pas de
	// moteur ouvert. install.sh délègue cette étape ici plutôt que de la
	// dupliquer en curl.
	if *installerVoix {
		dernier := ""
		err := synthese.Assurer(context.Background(), func(p synthese.Progression) {
			if p.Fichier != dernier {
				dernier = p.Fichier
				log.Printf("%d/%d %s", p.Index, p.Nombre, p.Fichier)
			}
		})
		if err != nil {
			log.Fatalf("téléchargement des poids: %v", err)
		}
		return
	}

	// Les chemins par défaut sont relatifs au binaire : le service reste
	// lançable depuis n'importe quel répertoire.
	root := binaryDir()

	if !synthese.ValiderVitesse(*speed) {
		log.Fatalf("speed %v out of bounds: expected between %v and %v", *speed, synthese.SpeedMin, synthese.SpeedMax)
	}
	if !synthese.ValiderHauteur(*pitch) {
		log.Fatalf("pitch %v out of bounds: expected between %v and %v", *pitch, synthese.PitchMin, synthese.PitchMax)
	}
	if !synthese.ValiderMoteur(*engineName) {
		log.Fatalf("engine %q: pocket or qwen", *engineName)
	}
	defAutotune.Enabled = *autotuneOn
	if err := defAutotune.Validate(); err != nil {
		log.Fatalf("config: %v", err)
	}

	// Le modèle n'est chargé qu'au premier énoncé — le service reste léger tant
	// que personne ne parle. Le chargement est une projection mémoire : il coûte
	// désormais des millisecondes, là où le daemon Python coûtait des secondes.
	voicesDir := resolve(root, "voix")
	// Qwen3-TTS n'est proposé que si son checkpoint est là : il ne se
	// télécharge pas tout seul, il pèse quatre gigaoctets.
	qwenDir := resolve(root, filepath.Join("voix", "qwen"))
	if cfg.QwenVoices != "" {
		qwenDir = cfg.QwenVoices
	}
	qwenOn := cfg.QwenModel != "" || qwen3tts.Locate() != ""
	if !qwenOn && *engineName == synthese.MoteurQwen {
		log.Fatalf("engine qwen: no %s in the Hugging Face cache, and no qwen_model in the config", qwen3tts.Repository)
	}
	engine := synthese.NouveauDiffere(func() (*synthese.Moteur, error) {
		m, err := synthese.Ouvrir(voicesDir, *voice, *player, *converter,
			*speed, *pitch, *eosThreshold)
		if err == nil && qwenOn {
			m.AvecQwen(synthese.QwenOptions{Dir: qwenDir, Model: cfg.QwenModel, Voice: *qwenVoice}, *engineName)
		}
		return m, err
	}, *idleTimeout)
	defer engine.Close()

	// La transcription suit le même principe : modèle chargé à la première
	// demande, libéré après la même inactivité que la synthèse.
	var transcripteur Transcriber
	if *sttDir != "" {
		td := NouveauTranscripteurDiffere(*sttDir, *idleTimeout)
		defer td.Close()
		transcripteur = td
	}

	var libererVoxtral func() bool
	if *voxtralFile != "" {
		carte := NouveauVoxtral(*voxtralFile, true, *idleTimeout)
		defer carte.Close()
		processeur := NouveauVoxtral(*voxtralFile, false, *idleTimeout)
		defer processeur.Close()
		transcripteur = transcripteurs{transcripteur, map[string]Transcriber{
			modeleVoxtral: carte, modeleVoxtralCPU: processeur,
		}}
		libererVoxtral = toutDecharger(carte.Decharger, processeur.Decharger)
	}

	var trads traducteurs
	var libererGemma func() bool
	if *gemmaFile != "" {
		carte := NouveauGemma(*gemmaFile, true, *idleTimeout)
		defer carte.Close()
		processeur := NouveauGemma(*gemmaFile, false, *idleTimeout)
		defer processeur.Close()
		trads = traducteurs{modeleGemma: carte, modeleGemmaCPU: processeur}
		libererGemma = toutDecharger(carte.Decharger, processeur.Decharger)
	}

	controller := synthese.NouveauControleur(engine)
	controller.Start()

	opts := serverOptions{autotune: defAutotune, defaultEngine: *engineName, libererVoxtral: libererVoxtral, libererGemma: libererGemma, traducteurs: trads}
	if qwenOn {
		opts.qwenVoices = func() []string { return synthese.VoixQwen(qwenDir) }
		opts.qwenVoice = *qwenVoice
		opts.prepare = engine.Preparer
		opts.liberer = engine.LibererCarte
		log.Printf("qwen3tts available, voices in %s (%s by default), %s engine by default", qwenDir, *qwenVoice, *engineName)
	}

	server := &http.Server{
		Addr:              *addr,
		Handler:           logRequests(newServerWith(controller, engine, *voice, engine.Voices, *speed, *pitch, opts, transcripteur)),
		ReadHeaderTimeout: 5 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("listening on http://%s — POST /say, /v1/audio/speech, /v1/audio/transcriptions(/stream), /v1/audio/translations, /v1/translations, /skip, /stop, GET /queue, /voices", *addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()

	<-stop
	log.Println("shutdown requested…")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	controller.Close()
	log.Println("stopped")
}

// logRequests trace chaque requête, sans le corps.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s (%s)", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}

// toutDecharger essaie chaque déchargement, et dit s'ils ont tous réussi.
func toutDecharger(decharger ...func() bool) func() bool {
	return func() bool {
		tous := true
		for _, d := range decharger {
			tous = d() && tous
		}
		return tous
	}
}

func binaryDir() string {
	path, err := os.Executable()
	if err != nil {
		return "."
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.Dir(path)
}

// resolve rend un chemin relatif absolu par rapport à la racine du projet.
func resolve(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	// Un chemin relatif existant depuis le répertoire courant a la priorité :
	// c'est le cas quand on lance `go run .` depuis les sources.
	if _, err := os.Stat(path); err == nil {
		abs, err := filepath.Abs(path)
		if err == nil {
			return abs
		}
	}
	return filepath.Join(root, path)
}
