package synthese

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ThiraSoft/gladyss/audio/autotune"
	"github.com/ThiraSoft/golem/pockettts"
)

// Moteur synthétise dans ce processus, par le moteur Go de golem, et pousse
// l'audio produit vers un lecteur. Il n'y a plus ni tube ni daemon : les frames
// arrivent par un callback, au fil de la génération.
type Moteur struct {
	engine   *pockettts.Engine
	catalog  *voiceCatalog
	settings pockettts.Settings

	sampleRate   int
	defaultVoice string
	defaultSpeed float64
	defaultPitch float64
	voices       []string
	player       string
	converter    string

	qwen          *moteurQwen // nil sans Qwen3-TTS configuré
	defaultEngine string

	mu     sync.Mutex                  // un énoncé à la fois : l'état du modèle est unique
	loaded map[string]*pockettts.Voice // voix déjà chargées, protégé par mu
	// rate est le débit de génération observé au dernier énoncé accéléré, en ×
	// temps réel. Protégé par mu.
	rate map[string]float64 // par moteur : Qwen sur la carte et Pocket ne vont pas au même train
}

// Ouvrir charge le modèle et la voix par défaut. voicesDir est le
// répertoire des voix locales ; player joue l'audio sur les haut-parleurs,
// converter applique la même chaîne de filtres hors lecture, pour la synthèse
// rendue au client HTTP. eosThreshold règle la détection de fin de parole du
// modèle (cf. main.go).
func Ouvrir(voicesDir, voice, player, converter string, speed, pitch, eosThreshold float64) (*Moteur, error) {
	lang, err := pockettts.LookupLanguage(pockettts.DefaultLanguage)
	if err != nil {
		return nil, err
	}
	weights := pockettts.Locate(lang.WeightsPath())
	if weights == "" {
		return nil, fmt.Errorf("no Pocket TTS weights for %s in the Hugging Face cache", lang.Name)
	}
	tokenizer := pockettts.Locate(lang.TokenizerPath())
	if tokenizer == "" {
		return nil, fmt.Errorf("no Pocket TTS tokenizer for %s in the Hugging Face cache", lang.Name)
	}

	engine, err := pockettts.Open(pockettts.Options{
		Weights: weights, Tokenizer: tokenizer, Language: lang.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("loading the model: %w", err)
	}

	// Le seuil est posé explicitement, y compris à zéro : c'est une vraie
	// valeur, réglée après mesure, et non un champ laissé vide.
	settings := pockettts.DefaultSettings(lang)
	settings.EndThreshold = eosThreshold

	catalog := newVoiceCatalog(voicesDir, lang)
	p := &Moteur{
		engine:       engine,
		catalog:      catalog,
		settings:     settings,
		sampleRate:   pockettts.SampleRate,
		defaultVoice: voice,
		defaultSpeed: speed,
		defaultPitch: pitch,
		voices:       catalog.names(),
		player:       player,
		converter:    converter,
		loaded:       map[string]*pockettts.Voice{},
	}

	// La voix par défaut est chargée maintenant plutôt qu'au premier énoncé :
	// c'est la seule préparation qui coûte, et un nom faux doit se voir au
	// démarrage, pas à la première phrase.
	if _, err := p.voice(voice); err != nil {
		engine.Close()
		return nil, err
	}

	log.Printf("engine ready — %s, %d Hz, %d voices, %s by default",
		lang.Name, p.sampleRate, len(p.voices), voice)
	return p, nil
}

// voice charge une voix, ou rend celle déjà en mémoire. L'appelant tient mu,
// sauf au démarrage où personne d'autre ne touche encore la structure.
func (p *Moteur) voice(name string) (*pockettts.Voice, error) {
	if v, ok := p.loaded[name]; ok {
		return v, nil
	}
	src, err := p.catalog.resolve(name)
	if err != nil {
		return nil, err
	}

	var v *pockettts.Voice
	if src.clone {
		// Encoder un enregistrement coûte quelques secondes ; on n'en paie le
		// prix qu'une fois par voix et par machine, puisque l'état est écrit à
		// côté du WAV et relu au démarrage suivant.
		start := time.Now()
		if v, err = p.engine.VoiceFromWAV(src.path); err != nil {
			return nil, fmt.Errorf("cloning voice %q from %s: %w", name, src.path, err)
		}
		log.Printf("voice %q cloned from %s in %v", name, filepath.Base(src.path),
			time.Since(start).Round(time.Millisecond))
		if err := p.engine.SaveVoice(p.catalog.cache(name), v); err != nil {
			// Le cache est un confort, pas une condition : la voix est prête.
			log.Printf("voice %q: could not cache the encoded state: %v", name, err)
		}
	} else if v, err = p.engine.LoadVoice(src.path); err != nil {
		return nil, fmt.Errorf("loading voice %q: %w", name, err)
	}

	p.loaded[name] = v
	return v, nil
}

// Frames synthétise l'énoncé et rend chaque frame d'échantillons, dans
// [-1, 1] à SampleRate, dès que le modèle la produit. C'est le niveau le plus
// bas du moteur : avatar s'en sert pour animer la bouche sur le son réel.
func (p *Moteur) Frames(ctx context.Context, e Enonce, frame func([]float32)) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.frames(ctx, e, frame)
}

// frames fait le travail sans prendre le verrou : les appelants internes le
// tiennent déjà.
func (p *Moteur) frames(ctx context.Context, e Enonce, frame func([]float32)) error {
	// L'autotune s'intercale entre le modèle et tout le reste : lecture,
	// rendu HTTP et bouche de l'avatar entendent la même voix accordée.
	var tuner *autotune.Tuner
	if e.Autotune != nil && e.Autotune.Enabled {
		var err error
		if tuner, err = autotune.New(p.sampleRate, *e.Autotune); err != nil {
			return err
		}
		out := frame
		frame = func(samples []float32) {
			if tuned := tuner.Process(samples); len(tuned) > 0 {
				out(tuned)
			}
		}
		defer func() {
			if rest := tuner.Flush(); len(rest) > 0 && ctx.Err() == nil {
				out(rest)
			}
		}()
	}
	if p.moteurDe(e) == MoteurQwen {
		if p.qwen == nil {
			return fmt.Errorf("engine %q is not configured on this service", MoteurQwen)
		}
		return p.qwen.frames(ctx, e, frame)
	}
	return p.framesPocket(ctx, e, frame)
}

// moteurDe dit quel moteur prononce l'énoncé.
func (p *Moteur) moteurDe(e Enonce) string {
	if e.Engine != "" {
		return e.Engine
	}
	if p.defaultEngine != "" {
		return p.defaultEngine
	}
	return MoteurPocket
}

// Preparer charge ce dont l'énoncé aura besoin, sans le prononcer : pour
// Qwen3-TTS, le modèle sur la carte et la voix. L'échec (une carte pleine, une
// voix absente) se dit alors à la requête, pas une fois l'énoncé en file.
func (p *Moteur) Preparer(e Enonce) error {
	if p.moteurDe(e) != MoteurQwen {
		return nil
	}
	if p.qwen == nil {
		return fmt.Errorf("engine %q is not configured on this service", MoteurQwen)
	}
	name := e.Voice
	if name == "" {
		name = p.qwen.opts.Voice
	}
	_, _, err := p.qwen.preparer(name)
	return err
}

// framesPocket est frames pour Pocket TTS.
func (p *Moteur) framesPocket(ctx context.Context, e Enonce, frame func([]float32)) error {
	name := e.Voice
	if name == "" {
		name = p.defaultVoice
	}
	v, err := p.voice(name)
	if err != nil {
		return err
	}

	settings := p.settings
	settings.Ctx = ctx
	settings.Frame = frame

	_, err = p.engine.Synthesize(e.Text, v, &settings)
	return err
}

// generate synthétise l'énoncé et écrit le PCM dans out au fil de la
// génération. C'est le seul endroit qui parle au moteur ; Speak et
// SynthesizeTo ne diffèrent que par la destination et par ce qu'ils en font.
//
// L'écriture au fil de l'eau est ce qui permet de commencer à jouer avant la
// fin de la génération : le moteur rend une frame de 80 ms à la fois, il n'y a
// aucune raison de les retenir.
//
// Une erreur d'écriture n'arrête pas la génération par elle-même : le lecteur
// tué par une annulation est le cas normal, et le contexte le dit déjà. On
// jette les frames suivantes plutôt que d'écrire dans un tube mort.
func (p *Moteur) generate(ctx context.Context, e Enonce, out io.Writer) error {
	broken := false
	return p.frames(ctx, e, func(samples []float32) {
		if broken {
			return
		}
		if _, err := out.Write(PCM(samples)); err != nil {
			broken = true
		}
	})
}

// PCM convertit des échantillons de [-1, 1] en PCM signé 16 bits little-endian,
// le format que ffplay et l'en-tête WAV attendent. Les valeurs hors bornes sont
// écrêtées : le modèle en produit rarement, et un débordement s'entendrait bien
// plus qu'un écrêtage.
func PCM(samples []float32) []byte {
	out := make([]byte, 2*len(samples))
	for i, s := range samples {
		v := s * 32768
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		binary.LittleEndian.PutUint16(out[2*i:], uint16(int16(v)))
	}
	return out
}

// Speak synthétise le texte et le joue jusqu'au bout, sauf annulation du contexte.
func (p *Moteur) Speak(ctx context.Context, e Enonce) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	speed := e.Speed
	if speed == 0 {
		speed = p.defaultSpeed
	}
	pitch := e.Pitch
	if pitch == 0 {
		pitch = p.defaultPitch
	}

	player := exec.Command(p.player, playerArgs(p.sampleRate, speed, pitch, e.Effects)...)
	playerStdin, err := player.StdinPipe()
	if err != nil {
		return err
	}
	player.Stderr = nil
	if err := player.Start(); err != nil {
		return fmt.Errorf("starting audio player %q: %w", p.player, err)
	}

	// Le périphérique de sortie met du temps à s'ouvrir, et ce réveil avale le
	// début de ce qu'on lui donne. On le fait donc porter sur du silence versé
	// dès maintenant, plutôt que sur le premier mot.
	primer := newPrimingWriter(playerStdin, p.sampleRate, speed)
	primer.start()

	// À l'annulation, le son doit cesser immédiatement : la génération s'arrête
	// d'elle-même par le contexte, mais le lecteur a déjà de l'audio en réserve.
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			if player.Process != nil {
				_ = player.Process.Kill()
			}
		case <-stopWatch:
		}
	}()

	// À vitesse normale ou ralentie, le lecteur ne peut pas dépasser le moteur :
	// on lui donne l'audio dès qu'il arrive, c'est le chemin le plus court vers
	// le premier son. Au-delà de 1×, il consommerait plus vite qu'on ne produit
	// et s'affamerait en cours d'énoncé ; pacedWriter mesure le débit réel et ne
	// retient que l'avance strictement nécessaire.
	var genErr error
	if speed <= 1.0 {
		genErr = p.generate(ctx, e, primer)
	} else {
		pacer := newPacedWriter(primer, p.sampleRate, speed, e.Text, p.rate[p.moteurDe(e)])
		genErr = p.generate(ctx, e, pacer)
		if genErr == nil {
			_ = pacer.Flush()
		}
		if pacer.rate > 0 {
			if p.rate == nil {
				p.rate = map[string]float64{}
			}
			p.rate[p.moteurDe(e)] = pacer.rate // sert de prior au prochain énoncé du même moteur
		}
	}

	close(stopWatch)
	<-watchDone
	_ = primer.Close()
	_ = playerStdin.Close()
	_ = player.Wait() // attend la fin de la lecture : garantit la séquentialité

	return genErr
}

// Synthesize produit l'audio d'un énoncé et le renvoie au lieu de le jouer.
// Commodité au-dessus de SynthesizeTo pour les appelants qui veulent le tout
// en mémoire.
func (p *Moteur) Synthesize(ctx context.Context, e Enonce) ([]byte, int, error) {
	var audio bytes.Buffer
	rate, err := p.SynthesizeTo(ctx, e, &audio)
	return audio.Bytes(), rate, err
}

// SynthesizeTo synthétise un énoncé et écrit le PCM dans out au fil de la
// génération, sans le jouer sur les haut-parleurs. Le PCM traverse la même
// chaîne de filtres que la lecture, via le convertisseur : à réglages égaux,
// /v1/audio/speech et /say sonnent pareil.
//
// Écrire au fil de l'eau est ce qui permet à un client de commencer à jouer
// avant la fin de la génération : le daemon produit l'audio par morceaux de
// ~30 ms, il n'y a aucune raison de les retenir.
//
// Le tube du daemon n'accepte qu'un énoncé à la fois : un appel pendant une
// lecture sur les haut-parleurs attend son tour, exactement comme un second Speak.
func (p *Moteur) SynthesizeTo(ctx context.Context, e Enonce, out io.Writer) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	speed := e.Speed
	if speed == 0 {
		speed = p.defaultSpeed
	}
	pitch := e.Pitch
	if pitch == 0 {
		pitch = p.defaultPitch
	}

	dest := out
	var conv *convertisseur

	// Sans filtre à appliquer, le PCM du moteur est déjà celui qu'on veut :
	// inutile de payer un processus de plus.
	if filter := audioFilters(p.sampleRate, speed, pitch, e.Effects); filter != "" {
		var err error
		if conv, err = demarrerConvertisseur(p.converter, converterArgs(p.sampleRate, filter), out); err != nil {
			return p.sampleRate, err
		}
		dest = conv.entree
	}

	genErr := p.generate(ctx, e, dest)

	if conv != nil {
		if convErr := conv.attendre(); genErr == nil && convErr != nil {
			return p.sampleRate, convErr
		}
	}
	return p.sampleRate, genErr
}

// convertisseur est un processus ffmpeg lancé pour un énoncé : il lit le PCM
// brut sur entree et rend le PCM filtré sur la sortie donnée au démarrage.
type convertisseur struct {
	cmd    *exec.Cmd
	entree io.WriteCloser
	diag   *queueBornee
}

// demarrerConvertisseur lance nom avec args, sa sortie standard vers out.
// Son stderr ne va pas sur celui du processus : chez un hôte qui dessine son
// écran (la TUI de nova), une erreur de ffmpeg s'y écrirait en travers. Il
// est gardé, borné, et joint à l'erreur que rend attendre.
func demarrerConvertisseur(nom string, args []string, out io.Writer) (*convertisseur, error) {
	cmd := exec.Command(nom, args...)
	entree, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	diag := &queueBornee{max: 4 << 10}
	cmd.Stdout = out
	cmd.Stderr = diag
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting converter %q: %w", nom, err)
	}
	return &convertisseur{cmd: cmd, entree: entree, diag: diag}, nil
}

// attendre ferme l'entrée du convertisseur et attend sa fin. Un échec porte
// ce que le processus a écrit sur son stderr.
func (c *convertisseur) attendre() error {
	_ = c.entree.Close()
	if err := c.cmd.Wait(); err != nil {
		if msg := strings.TrimSpace(c.diag.String()); msg != "" {
			return fmt.Errorf("audio conversion: %w: %s", err, msg)
		}
		return fmt.Errorf("audio conversion: %w", err)
	}
	return nil
}

// SampleRate renvoie le taux du PCM produit. Il est connu dès le
// démarrage : les en-têtes HTTP et l'en-tête WAV doivent partir avant le
// premier octet d'audio, donc avant toute synthèse.
func (p *Moteur) SampleRate() int { return p.sampleRate }

// Voices renvoie le catalogue annoncé par le moteur au démarrage.
func (p *Moteur) Voices() []string { return p.voices }

// Close libère la projection mémoire des poids, et la carte si Qwen3-TTS
// l'occupait.
func (p *Moteur) Close() error {
	if p.qwen != nil {
		p.qwen.fermer()
	}
	return p.engine.Close()
}

// FermerSiLibre ferme le moteur s'il ne prononce rien, et dit s'il l'a fait.
// La décharge pour inactivité passe par là : fermer pendant un énoncé
// libérerait sous lui les poids, et avec Qwen la carte.
func (p *Moteur) FermerSiLibre() bool {
	if !p.mu.TryLock() {
		return false
	}
	defer p.mu.Unlock()
	_ = p.Close()
	return true
}

// LibererCarte ferme Qwen3-TTS et rend sa mémoire à la carte ; Pocket reste
// chargé. Faux si un énoncé est en cours : on ne libère rien sous lui. Le
// prochain énoncé qui demande Qwen le recharge.
func (p *Moteur) LibererCarte() bool {
	if p.qwen == nil {
		return true
	}
	if !p.mu.TryLock() {
		return false
	}
	defer p.mu.Unlock()
	p.qwen.fermer()
	return true
}

// AvecQwen ajoute le moteur Qwen3-TTS, qui ne sera chargé qu'au premier
// énoncé qui le demande. defaultEngine est le moteur des énoncés qui n'en
// nomment pas.
func (p *Moteur) AvecQwen(o QwenOptions, defaultEngine string) {
	p.qwen = &moteurQwen{opts: o}
	p.defaultEngine = defaultEngine
}

// Catalogue liste les voix prédéfinies de la langue du modèle présentes dans
// le cache Hugging Face.
func Catalogue() []string {
	lang, err := pockettts.LookupLanguage(pockettts.DefaultLanguage)
	if err != nil {
		return nil
	}
	return pockettts.LocateVoices(lang)
}

// Voix bascule sur une autre voix, nommée comme à l'ouverture. Elle attend
// l'énoncé en cours, s'il y en a un, et garde la voix courante si la
// nouvelle ne charge pas.
func (p *Moteur) Voix(source string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.voice(source); err != nil {
		return err
	}
	p.defaultVoice = source
	return nil
}

// playerArgs construit la ligne de commande ffplay pour lire du PCM brut
// sur son entrée standard, avec un buffer minimal pour couper court à la latence.
func playerArgs(sampleRate int, speed, pitch float64, effects []Effect) []string {
	args := []string{
		"-nodisp", "-autoexit", "-loglevel", "quiet",
		"-f", "s16le", "-ar", strconv.Itoa(sampleRate), "-ch_layout", "mono",
		"-probesize", "32", "-analyzeduration", "0",
		"-infbuf",
	}
	if filter := audioFilters(sampleRate, speed, pitch, effects); filter != "" {
		args = append(args, "-af", filter)
	}
	return append(args, "-i", "pipe:0")
}

// converterArgs construit la ligne ffmpeg qui applique la chaîne de
// filtres à du PCM lu sur stdin et rend du PCM au même format sur stdout.
// Le taux d'échantillonnage est forcé en sortie : un filtre de hauteur passe
// par asetrate, qui le change en chemin.
func converterArgs(sampleRate int, filter string) []string {
	rate := strconv.Itoa(sampleRate)
	return []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "s16le", "-ar", rate, "-ch_layout", "mono",
		"-i", "pipe:0",
		"-af", filter,
		"-f", "s16le", "-ar", rate, "-ac", "1",
		"pipe:1",
	}
}

// queueBornee garde les derniers octets écrits, jusqu'à max : assez pour le
// message d'erreur d'un convertisseur, jamais de quoi grossir sans fin si
// celui-ci bavarde. Elle ne sert qu'à un processus à la fois, mais os/exec
// y écrit depuis sa propre goroutine : d'où le verrou.
type queueBornee struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (q *queueBornee) Write(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.buf = append(q.buf, p...)
	if len(q.buf) > q.max {
		q.buf = append([]byte(nil), q.buf[len(q.buf)-q.max:]...)
	}
	return len(p), nil
}

func (q *queueBornee) String() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return string(q.buf)
}
