package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	leagueID    = 131 // the "Kenya" classic league, so everyone in it is a Kenyan player
	standingURL = "https://fantasy.premierleague.com/api/leagues-classic/%d/standings/?page_standings=%d"
	cacheTTL    = 5 * time.Minute
	maxPages    = 20000000000 // safety cap so we never loop forever
)

// Player is one row of the standings.
type Player struct {
	Entry      int    `json:"entry"`
	EntryName  string `json:"entry_name"`
	PlayerName string `json:"player_name"`
	Rank       int    `json:"rank"`
	LastRank   int    `json:"last_rank"`
	EventTotal int    `json:"event_total"`
	Total      int    `json:"total"`
}

type standingsResponse struct {
	Standings struct {
		HasNext bool     `json:"has_next"`
		Page    int      `json:"page"`
		Results []Player `json:"results"`
	} `json:"standings"`
}

// ---- tiny in-memory cache so we don't hammer the FPL API ----

var (
	mu        sync.Mutex
	cached    []Player
	cachedAt  time.Time
	httpClient = &http.Client{Timeout: 15 * time.Second}
)

func fetchPage(page int) (*standingsResponse, error) {
	url := fmt.Sprintf(standingURL, leagueID, page)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (fpl-kenya-api)")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("FPL API returned status %d for page %d", resp.StatusCode, page)
	}

	var out standingsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// allPlayers walks every page of the league and returns all players (cached).
func allPlayers() ([]Player, error) {
	mu.Lock()
	defer mu.Unlock()

	if cached != nil && time.Since(cachedAt) < cacheTTL {
		return cached, nil
	}

	var players []Player
	for page := 1; page <= maxPages; page++ {
		res, err := fetchPage(page)
		if err != nil {
			return nil, err
		}
		players = append(players, res.Standings.Results...)
		if !res.Standings.HasNext {
			break
		}
	}

	cached = players
	cachedAt = time.Now()
	return players, nil
}

// ---- HTTP handler ----

// GET /player?entry_name=Keter
// GET /player?player_name=Brian
// Matching is case-insensitive and partial (substring).
func playerHandler(w http.ResponseWriter, r *http.Request) {
	entryName := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("entry_name")))
	playerName := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("player_name")))

	if entryName == "" && playerName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "provide entry_name or player_name, e.g. /player?player_name=brian",
		})
		return
	}

	players, err := allPlayers()
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	matches := []Player{}
	for _, p := range players {
		if entryName != "" && strings.Contains(strings.ToLower(p.EntryName), entryName) {
			matches = append(matches, p)
			continue
		}
		if playerName != "" && strings.Contains(strings.ToLower(p.PlayerName), playerName) {
			matches = append(matches, p)
		}
	}

	if len(matches) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no player found"})
		return
	}
	writeJSON(w, http.StatusOK, matches)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func main() {
	http.HandleFunc("/player", playerHandler)

	addr := ":8080"
	log.Println("listening on", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}