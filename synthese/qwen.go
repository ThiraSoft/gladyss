package synthese

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ThiraSoft/golem/audio/wav"
	"github.com/ThiraSoft/golem/qwen3tts"
)

// Les deux moteurs de synthèse. Pocket TTS tourne sur le processeur et se
// charge en quelques millisecondes ; Qwen3-TTS tourne sur la carte, clone une
// voix depuis un enregistrement et sa transcription, et coûte quelques
// secondes au premier énoncé.
const (
	MoteurPocket = "pocket"
	MoteurQwen   = "qwen"
)

// ValiderMoteur dit si le nom désigne un moteur connu ; vide vaut celui du
// service.
func ValiderMoteur(nom string) bool { return nom == "" || nom == MoteurPocket || nom == MoteurQwen }

// QwenOptions règle le moteur Qwen3-TTS.
type QwenOptions struct {
	// Dir est le répertoire des voix : <nom>.wav et <nom>.txt (ce que dit
	// l'enregistrement), ou <nom>.qwen.json, le prompt déjà calculé, écrit à
	// côté au premier usage.
	Dir string
	// Model est le répertoire du checkpoint ; vide, le cache Hugging Face.
	Model string
	// Voice est la voix par défaut du moteur.
	Voice string
}

// ErreurVoix est une voix Qwen absente ou inutilisable : une faute de la
// requête, pas une panne du moteur.
type ErreurVoix struct{ err error }

func (e *ErreurVoix) Error() string {
	if e.err == nil {
		return "unusable qwen voice"
	}
	return e.err.Error()
}
func (e *ErreurVoix) Unwrap() error { return e.err }

func erreurVoix(format string, args ...any) error {
	return &ErreurVoix{fmt.Errorf(format, args...)}
}

// VoixQwen liste les voix du répertoire, sans rien charger.
func VoixQwen(dir string) []string {
	seen := map[string]bool{}
	for _, pattern := range []string{"*.qwen.json", "*.txt"} {
		found, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, p := range found {
			name := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(p), ".qwen.json"), ".txt")
			if strings.HasSuffix(p, ".txt") {
				if _, err := os.Stat(filepath.Join(dir, name+".wav")); err != nil {
					continue
				}
			}
			seen[name] = true
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// moteurQwen est le modèle sur la carte et les voix déjà préparées. Il est
// ouvert au premier énoncé qui le demande et fermé avec le Moteur.
type moteurQwen struct {
	opts   QwenOptions
	mu     sync.Mutex
	model  *qwen3tts.Model
	voices map[string]*qwen3tts.Voice
}

// ouvrir charge le modèle s'il ne l'est pas. Un échec, typiquement une carte
// déjà pleine, est rendu tel quel : le service le dit à la requête plutôt que
// de basculer en douce sur l'autre moteur.
func (q *moteurQwen) ouvrir() (*qwen3tts.Model, error) {
	if q.model != nil {
		return q.model, nil
	}
	start := time.Now()
	m, err := qwen3tts.Open(qwen3tts.Options{Dir: q.opts.Model, Vulkan: true})
	if err != nil {
		return nil, fmt.Errorf("qwen3tts: %w", err)
	}
	q.model = m
	q.voices = map[string]*qwen3tts.Voice{}
	log.Printf("qwen3tts ready in %v", time.Since(start).Round(time.Millisecond))
	return m, nil
}

// voix rend le prompt d'une voix : le cache JSON s'il existe, sinon le WAV et
// sa transcription, encodés puis mis en cache.
func (q *moteurQwen) voix(name string) (*qwen3tts.Voice, error) {
	if v, ok := q.voices[name]; ok {
		return v, nil
	}
	if strings.ContainsAny(name, `/\`) || name == "" || name[0] == '.' {
		return nil, erreurVoix("qwen voice %q: not a name", name)
	}
	cache := filepath.Join(q.opts.Dir, name+".qwen.json")
	if v, err := qwen3tts.LoadVoice(cache); err == nil {
		q.voices[name] = v
		return v, nil
	}
	text, err := os.ReadFile(filepath.Join(q.opts.Dir, name+".txt"))
	if err != nil {
		return nil, erreurVoix("unknown qwen voice %q: no %s.qwen.json, nor %s.wav and %s.txt in %s", name, name, name, name, q.opts.Dir)
	}
	f, err := os.Open(filepath.Join(q.opts.Dir, name+".wav"))
	if err != nil {
		return nil, erreurVoix("qwen voice %q: %w", name, err)
	}
	samples, rate, err := wav.Read(f)
	f.Close()
	if err != nil {
		return nil, erreurVoix("qwen voice %q: %w", name, err)
	}
	if rate != qwen3tts.SampleRate {
		return nil, erreurVoix("qwen voice %q: %d Hz, the model reads %d", name, rate, qwen3tts.SampleRate)
	}
	start := time.Now()
	v, err := q.model.NewVoice(samples, strings.TrimSpace(string(text)))
	if err != nil {
		return nil, erreurVoix("qwen voice %q: %w", name, err)
	}
	log.Printf("qwen voice %q cloned in %v", name, time.Since(start).Round(time.Millisecond))
	if err := qwen3tts.SaveVoice(cache, v); err != nil {
		log.Printf("qwen voice %q: could not cache the prompt: %v", name, err)
	}
	q.voices[name] = v
	return v, nil
}

// preparer ouvre le modèle et la voix, sans rien dire.
func (q *moteurQwen) preparer(name string) (*qwen3tts.Model, *qwen3tts.Voice, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	m, err := q.ouvrir()
	if err != nil {
		return nil, nil, err
	}
	v, err := q.voix(name)
	return m, v, err
}

func (q *moteurQwen) fermer() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.model != nil {
		q.model.Close()
		q.model = nil
	}
}

// framesQwen est frames pour Qwen3-TTS. Le modèle boucle parfois sans fin :
// le plafond de qwen3tts (douze trames par seconde, quatre secondes plus un
// cinquième de seconde par caractère) l'arrête. En direct, ce qui est joué
// l'est : on ne retire pas au sort après coup comme legumemusic, on le note.
func (q *moteurQwen) frames(ctx context.Context, e Enonce, frame func([]float32)) error {
	name := e.Voice
	if name == "" {
		name = q.opts.Voice
	}
	m, v, err := q.preparer(name)
	if err != nil {
		return err
	}
	s := qwen3tts.DefaultSettings()
	s.Seed = uint64(time.Now().UnixNano())
	frames, capped, err := m.Speak(ctx, e.Text, v, s, func(x []float32) error {
		frame(x)
		return nil
	})
	if capped {
		log.Printf("qwen3tts: %q stopped by the cap after %d frames (%.1f s): the model was looping",
			e.Text, frames, float64(frames)/qwen3tts.FrameRate)
	}
	return err
}
