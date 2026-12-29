// Package sections décide quelles sections d'état envoyer à chaque rapport : celles qui ont changé depuis le dernier
// envoi accepté, et celles dont le délai est écoulé. Toutes partent au démarrage.
package sections

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// Section est une partie de l'état du cluster.
type Section struct {
	Name    string
	Every   time.Duration
	Collect func(ctx context.Context) any
	// Fingerprint, si elle existe, ne garde de la valeur que ce qui doit la faire repartir avant son délai.
	Fingerprint func(v any) any
}

// Skip, renvoyé par Collect, laisse la section de côté pour cette fois : rien n'a pu être lu, rien ne part et
// ce qui a été envoyé reste valable.
var Skip any = skip{}

type skip struct{}

// Pending est le résultat de Due : les sections à envoyer et leur empreinte.
type Pending struct {
	Values map[string]any
	Hashes map[string]string
}

type entry struct {
	hash string
	at   time.Time
}

// Scheduler garde la mémoire des envois.
type Scheduler struct {
	sections []Section
	accepted map[string]entry
}

// New prépare un Scheduler.
func New(sections []Section) *Scheduler {
	return &Scheduler{sections: sections, accepted: map[string]entry{}}
}

// Due calcule les sections et renvoie celles à envoyer.
func (s *Scheduler) Due(ctx context.Context, now time.Time) Pending {
	p := Pending{Values: map[string]any{}, Hashes: map[string]string{}}
	for _, sec := range s.sections {
		v := sec.Collect(ctx)
		if v == Skip {
			continue
		}
		h := sec.hash(v)
		if a, sent := s.accepted[sec.Name]; !sent || a.hash != h || now.Sub(a.at) >= sec.Every {
			p.Values[sec.Name], p.Hashes[sec.Name] = v, h
		}
	}
	if len(p.Values) == 0 {
		return Pending{}
	}
	return p
}

// Accept retient que les sections de p ont été reçues par l'API.
func (s *Scheduler) Accept(p Pending, now time.Time) {
	for name, h := range p.Hashes {
		s.accepted[name] = entry{hash: h, at: now}
	}
}

// CollectAll calcule toutes les sections, sans rien retenir.
func (s *Scheduler) CollectAll(ctx context.Context) map[string]any {
	out := map[string]any{}
	for _, sec := range s.sections {
		if v := sec.Collect(ctx); v != Skip {
			out[sec.Name] = v
		}
	}
	return out
}

func (s Section) hash(v any) string {
	if s.Fingerprint != nil {
		v = s.Fingerprint(v)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
