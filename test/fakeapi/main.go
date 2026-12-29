// Fausse API Monitaroo pour l'essai de bout en bout : elle répond comme le contrat (docs/protocol.md) et note
// chaque requête dans un fichier JSONL.
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

var agentToken = regexp.MustCompile(`^mta_[A-Za-z0-9_-]{43}$`)

// La seule Team de la fausse API a un projet, le n° 12.
const projectID, projectName = 12, "Projet e2e"

var environments = map[string]bool{"": true, "local": true, "dev": true, "staging": true, "preproduction": true, "production": true}

type server struct {
	teamToken string
	mu        sync.Mutex
	// clusters donne le jeton de chaque cluster, par identifiant.
	clusters map[string]string
	logFile  *os.File
}

type entry struct {
	Time      time.Time       `json:"time"`
	Path      string          `json:"path"`
	Status    int             `json:"status"`
	Auth      string          `json:"auth"`
	Protocol  string          `json:"protocol"`
	UserAgent string          `json:"user_agent"`
	Encoding  string          `json:"encoding"`
	Bytes     int             `json:"bytes"`
	Body      json.RawMessage `json:"body,omitempty"`
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *server) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		size := len(body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			if z, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
				body, _ = io.ReadAll(z)
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		e := entry{
			Time: time.Now().UTC(), Path: r.URL.Path, Status: rec.status, Protocol: r.Header.Get("X-Agent-Protocol"),
			UserAgent: r.Header.Get("User-Agent"), Encoding: r.Header.Get("Content-Encoding"), Bytes: size,
		}
		// Le genre du jeton, jamais le jeton.
		switch token := bearer(r); {
		case strings.HasPrefix(token, "mtt_"):
			e.Auth = "team"
		case strings.HasPrefix(token, "mta_"):
			e.Auth = "agent"
		}
		if json.Valid(body) {
			e.Body = body
		}
		line, _ := json.Marshal(e)
		s.mu.Lock()
		_, _ = s.logFile.Write(append(line, '\n'))
		s.mu.Unlock()
	})
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) register(w http.ResponseWriter, r *http.Request) {
	if bearer(r) != s.teamToken {
		reply(w, http.StatusUnauthorized, map[string]string{"message": "Jeton de Team invalide."})
		return
	}
	var body struct {
		AgentToken  string `json:"agent_token"`
		Name        string `json:"name"`
		ProjectID   int    `json:"project_id"`
		Environment string `json:"environment"`
		Facts       struct {
			UID string `json:"uid"`
		} `json:"facts"`
	}
	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil || !agentToken.MatchString(body.AgentToken) || body.Facts.UID == "" ||
		(body.ProjectID != 0 && body.ProjectID != projectID) || !environments[body.Environment] {
		reply(w, http.StatusUnprocessableEntity, map[string]string{"message": "Données invalides."})
		return
	}
	s.mu.Lock()
	_, known := s.clusters[body.Facts.UID]
	s.clusters[body.Facts.UID] = body.AgentToken
	s.mu.Unlock()
	status := http.StatusCreated
	if known {
		status = http.StatusOK
	}
	reply(w, status, map[string]any{
		"cluster": map[string]any{"id": 1, "name": body.Name, "project": projectName, "environment": body.Environment},
		"team":    map[string]string{"name": "Équipe e2e"},
	})
}

func (s *server) report(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	known := false
	for _, token := range s.clusters {
		known = known || token == bearer(r)
	}
	s.mu.Unlock()
	if !known {
		reply(w, http.StatusUnauthorized, map[string]string{"message": "Jeton inconnu."})
		return
	}
	reply(w, http.StatusAccepted, map[string]int{"accepted": 1})
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "adresse d'écoute")
	logPath := flag.String("log", "/srv/requests.jsonl", "journal des requêtes")
	team := flag.String("team-token", "", "jeton de Team accepté")
	flag.Parse()

	f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	s := &server{teamToken: *team, clusters: map[string]string{}, logFile: f}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/agent/v1/cluster/register", s.register)
	mux.HandleFunc("POST /api/agent/v1/cluster/report", s.report)
	log.Printf("fausse API sur %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, s.record(mux)))
}
