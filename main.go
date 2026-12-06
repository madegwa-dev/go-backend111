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
	maxPages    = 7650 // safety cap so we never loop forever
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

func main() {package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	leagueID    = 131 // the "Kenya" classic league, so everyone in it is a Kenyan player
	standingURL = "https://fantasy.premierleague.com/api/leagues-classic/%d/standings/?page_standings=%d"
	maxPages    = 7650 // safety cap so we never loop forever

	batchSize    = 200              // pages per batch
	workers      = 20               // concurrent HTTP requests per batch (lower this if you get 429s)
	maxRetries   = 3                // retries per page
	refreshEvery = 10 * time.Minute // how often to rebuild the data after a full load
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

	// pre-lowercased copies so searching is fast (unexported, so not in JSON)
	entryLower  string
	playerLower string
}

type standingsResponse struct {
	Standings struct {
		HasNext bool     `json:"has_next"`
		Page    int      `json:"page"`
		Results []Player `json:"results"`
	} `json:"standings"`
}

type pageResult struct {
	page int
	res  *standingsResponse
	err  error
}

// ---- in-memory store that is filled as pages arrive ----

type store struct {
	mu          sync.RWMutex
	players     []Player
	pagesLoaded int
	pagesFailed int
	complete    bool
}

func (s *store) add(ps []Player) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range ps {
		p.entryLower = strings.ToLower(p.EntryName)
		p.playerLower = strings.ToLower(p.PlayerName)
		s.players = append(s.players, p)
	}
	s.pagesLoaded++
}

func (s *store) markFailed() {
	s.mu.Lock()
	s.pagesFailed++
	s.mu.Unlock()
}

func (s *store) markComplete() {
	s.mu.Lock()
	s.complete = true
	s.mu.Unlock()
}

// current is the store the API reads from. It is swapped atomically on refresh.
var current atomic.Pointer[store]

var httpClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        workers * 2,
		MaxIdleConnsPerHost: workers * 2,
		IdleConnTimeout:     90 * time.Second,
	},
}

// ---- fetching ----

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

func fetchWithRetry(page int) (*standingsResponse, error) {
	var err error
	for attempt := 0; attempt < maxRetries; attempt++ {
		var res *standingsResponse
		res, err = fetchPage(page)
		if err == nil {
			return res, nil
		}
		time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
	}
	return nil, err
}

// loadBatch fetches pages [start, end] concurrently using a worker pool.
// Results travel over a channel and are written into the store as they arrive.
// It returns true if the last page of the league was reached.
func loadBatch(s *store, start, end int) bool {
	jobs := make(chan int)
	results := make(chan pageResult)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				res, err := fetchWithRetry(p)
				results <- pageResult{page: p, res: res, err: err}
			}
		}()
	}

	// producer: feed page numbers to the workers
	go func() {
		for p := start; p <= end; p++ {
			jobs <- p
		}
		close(jobs)
	}()

	// close results once every worker is done
	go func() {
		wg.Wait()
		close(results)
	}()

	// collector (this goroutine): stream results into memory
	lastReached := false
	for r := range results {
		if r.err != nil {
			log.Printf("page %d failed: %v", r.page, r.err)
			s.markFailed()
			continue
		}
		s.add(r.res.Standings.Results)
		if !r.res.Standings.HasNext {
			lastReached = true
		}
	}
	return lastReached
}

// loadInto fills a store batch by batch (200 pages at a time).
func loadInto(s *store) {
	started := time.Now()
	for start := 1; start <= maxPages; start += batchSize {
		end := min(start+batchSize-1, maxPages)
		last := loadBatch(s, start, end)

		s.mu.RLock()
		log.Printf("batch %d-%d done: %d pages, %d players loaded", start, end, s.pagesLoaded, len(s.players))
		s.mu.RUnlock()

		if last {
			break
		}
	}
	s.markComplete()
	log.Printf("full load finished in %s", time.Since(started).Round(time.Second))
}

// refreshLoop loads data forever. The very first load is published immediately
// so searches work (on partial data) while it streams in. Later refreshes build
// a fresh store in the background and swap it in only when it is complete.
func refreshLoop() {
	for {
		next := &store{}
		first := current.Load().pagesLoaded == 0 && !current.Load().complete
		if first {
			current.Store(next)
		}

		loadInto(next)
		current.Store(next)

		time.Sleep(refreshEvery)
	}
}

// ---- HTTP handler ----

type searchResponse struct {
	Complete     bool     `json:"complete"`      // false = still loading, results may be partial
	PagesLoaded  int      `json:"pages_loaded"`
	PagesFailed  int      `json:"pages_failed"`
	TotalMatches int      `json:"total_matches"`
	Results      []Player `json:"results"`
}

// GET /player?entry_name=Keter
// GET /player?player_name=Brian&limit=20
// Matching is case-insensitive and partial (substring).
func playerHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entryName := strings.ToLower(strings.TrimSpace(q.Get("entry_name")))
	playerName := strings.ToLower(strings.TrimSpace(q.Get("player_name")))

	if entryName == "" && playerName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "provide entry_name or player_name, e.g. /player?player_name=brian",
		})
		return
	}

	limit := 50
	if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 {
		limit = min(l, 500)
	}

	s := current.Load()
	s.mu.RLock()
	matches := []Player{}
	for _, p := range s.players {
		if entryName != "" && strings.Contains(p.entryLower, entryName) {
			matches = append(matches, p)
			continue
		}
		if playerName != "" && strings.Contains(p.playerLower, playerName) {
			matches = append(matches, p)
		}
	}
	resp := searchResponse{
		Complete:    s.complete,
		PagesLoaded: s.pagesLoaded,
		PagesFailed: s.pagesFailed,
	}
	s.mu.RUnlock()

	// pages arrive out of order, so sort by rank before returning
	sort.Slice(matches, func(i, j int) bool { return matches[i].Rank < matches[j].Rank })

	resp.TotalMatches = len(matches)
	if len(matches) > limit {
		matches = matches[:limit]
	}
	resp.Results = matches

	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func main() {
	current.Store(&store{})
	go refreshLoop() // load in the background so the server starts instantly

	http.HandleFunc("/player", playerHandler)

	addr := ":8080"
	log.Println("listening on", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
	http.HandleFunc("/player", playerHandler)

	addr := ":8080"
	log.Println("listening on", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}