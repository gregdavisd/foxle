package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lib/pq"
	"golang.org/x/crypto/bcrypt"
	"gopkg.in/ini.v1"
)

// ==================== CONFIG ====================

type Config struct {
	App struct {
		Name      string
		Port      string
		SecretKey string
		BaseURL   string
	}
	Database struct {
		Host     string
		Port     string
		User     string
		Password string
		DBName   string
		SSLMode  string
		MaxIdle  int
		MaxOpen  int
	}
	Game struct {
		WordLength  int
		MaxAttempts int
		Timezone    string
	}
}

func loadConfig(path string) (*Config, error) {
	cfg := &Config{}
	iniCfg, err := ini.Load(path)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	app := iniCfg.Section("app")
	cfg.App.Name = app.Key("name").String()
	cfg.App.Port = app.Key("port").String()
	cfg.App.SecretKey = app.Key("secret_key").String()
	cfg.App.BaseURL = app.Key("base_url").String()

	db := iniCfg.Section("database")
	cfg.Database.Host = db.Key("host").String()
	cfg.Database.Port = db.Key("port").String()
	cfg.Database.User = db.Key("user").String()
	cfg.Database.Password = db.Key("password").String()
	cfg.Database.DBName = db.Key("dbname").String()
	cfg.Database.SSLMode = db.Key("sslmode").String()
	cfg.Database.MaxIdle, _ = db.Key("max_idle_conns").Int()
	cfg.Database.MaxOpen, _ = db.Key("max_open_conns").Int()

	game := iniCfg.Section("game")
	cfg.Game.WordLength, _ = game.Key("word_length").Int()
	cfg.Game.MaxAttempts, _ = game.Key("max_attempts").Int()
	cfg.Game.Timezone = game.Key("timezone").String()

	if cfg.App.Port == "" {
		cfg.App.Port = "8080"
	}
	if cfg.Database.MaxIdle == 0 {
		cfg.Database.MaxIdle = 5
	}
	if cfg.Database.MaxOpen == 0 {
		cfg.Database.MaxOpen = 25
	}
	if cfg.Game.WordLength == 0 {
		cfg.Game.WordLength = 5
	}
	if cfg.Game.MaxAttempts == 0 {
		cfg.Game.MaxAttempts = 6
	}
	if cfg.Game.Timezone == "" {
		cfg.Game.Timezone = "UTC"
	}
	cfg.App.BaseURL = normalizeBaseURL(cfg.App.BaseURL)

	if len(strings.TrimSpace(cfg.App.SecretKey)) < 32 || strings.Contains(cfg.App.SecretKey, "change-in-production") {
		return nil, fmt.Errorf("app.secret_key must be at least 32 chars and not a placeholder")
	}
	if strings.TrimSpace(cfg.Database.Password) == "" || cfg.Database.Password == "postgres" {
		return nil, fmt.Errorf("database.password must be set to a non-default value")
	}

	return cfg, nil
}

func normalizeBaseURL(raw string) string {
	base := strings.TrimSpace(raw)
	if base == "" || base == "/" {
		return "/"
	}

	if !strings.HasPrefix(base, "/") {
		base = "/" + base
	}

	base = strings.TrimRight(base, "/")
	if base == "" {
		return "/"
	}

	return base
}

func withBase(baseURL, route string) string {
	if route == "" {
		route = "/"
	}
	if !strings.HasPrefix(route, "/") {
		route = "/" + route
	}

	if baseURL == "/" {
		return route
	}
	if route == "/" {
		return baseURL + "/"
	}

	return baseURL + route
}

// ==================== WORD LIST ====================

var validWords []string
var validWordSet map[string]bool

func loadWordList() error {
	data, err := os.ReadFile("wordlist/words.txt")
	if err != nil {
		return fmt.Errorf("failed to read word list: %w", err)
	}

	validWords = strings.Fields(strings.ToLower(string(data)))
	validWordSet = make(map[string]bool)
	for _, w := range validWords {
		validWordSet[w] = true
	}
	return nil
}

// ==================== GAME STATE ====================

type GameResult struct {
	Won       bool
	Word      string
	Attempts  int
	Guesses   []string
	Stats     UserStats
	IsWOTD    bool
	WOTDWord  string
	WOTDCount int
}

type UserStats struct {
	GamesPlayed   int
	GamesWon      int
	CurrentStreak int
	MaxStreak     int
	LastPlayed    string
}

type SessionInfo struct {
	UserID       int
	Username     string
	IsGuest      bool
	ExpiresAt    time.Time
	GuestHistory []GuestHistoryEntry
}

type GameSession struct {
	Word      string
	IsWOTD    bool
	Attempts  int
	Guesses   []string
	Results   [][]int
	Completed bool
	Won       bool
	Saved     bool
}

type GuestHistoryEntry struct {
	Word     string   `json:"word"`
	Attempts int      `json:"attempts"`
	Won      bool     `json:"won"`
	Guesses  []string `json:"guesses"`
	PlayedAt string   `json:"played_at"`
}

// ==================== DATABASE ====================

type Database struct {
	*sql.DB
}

var errInvalidCredentials = errors.New("invalid credentials")

func NewDatabase(cfg *Config) (*Database, error) {
	dsn := fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=%s",
		cfg.Database.Host,
		cfg.Database.Port,
		cfg.Database.User,
		cfg.Database.Password,
		cfg.Database.DBName,
		cfg.Database.SSLMode,
	)

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}

	db.SetMaxIdleConns(cfg.Database.MaxIdle)
	db.SetMaxOpenConns(cfg.Database.MaxOpen)

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	return &Database{db}, nil
}

func (d *Database) InitSchema(schemaPath string) error {
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		return fmt.Errorf("failed to read schema: %w", err)
	}
	_, err = d.Exec(string(data))
	return err
}

func (d *Database) AuthenticateOrCreateUser(username, password string) (int, error) {
	var id int
	var storedHash sql.NullString
	err := d.QueryRow("SELECT id, COALESCE(password_hash, '') FROM users WHERE username = $1", username).Scan(&id, &storedHash)
	if err == sql.ErrNoRows {
		hash, err := hashPassword(password)
		if err != nil {
			return 0, err
		}
		err = d.QueryRow(
			"INSERT INTO users (username, password_hash, display_name) VALUES ($1, $2, $3) RETURNING id",
			username, hash, username,
		).Scan(&id)
		if err != nil {
			return 0, err
		}
		_, err = d.Exec("INSERT INTO user_stats (user_id) VALUES ($1) ON CONFLICT DO NOTHING", id)
		return id, err
	}
	if err != nil {
		return 0, err
	}

	hash := strings.TrimSpace(storedHash.String)
	if hash == "" {
		return 0, errInvalidCredentials
	}

	if verifyPassword(password, hash) {
		_, _ = d.Exec("INSERT INTO user_stats (user_id) VALUES ($1) ON CONFLICT DO NOTHING", id)
		return id, nil
	}

	return 0, errInvalidCredentials
}

func (d *Database) GetStats(userID int) (*UserStats, error) {
	stats := &UserStats{}
	err := d.QueryRow(
		"SELECT games_played, games_won, current_streak, max_streak, COALESCE(last_played::text, '') FROM user_stats WHERE user_id = $1",
		userID,
	).Scan(&stats.GamesPlayed, &stats.GamesWon, &stats.CurrentStreak, &stats.MaxStreak, &stats.LastPlayed)
	if err == sql.ErrNoRows {
		return &UserStats{}, nil
	}
	return stats, err
}

func (d *Database) RecordGame(userID int, word string, attempts int, won bool, guesses []string, gameType string) error {
	if gameType == "practice" {
		// Practice games are intentionally not persisted.
		return nil
	}

	_, err := d.Exec(
		`INSERT INTO games (user_id, word, attempts, won, guesses, game_type) 
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		userID, word, attempts, won, pq.Array(guesses), gameType,
	)
	if err != nil {
		return err
	}

	if gameType == "wotd" {
		_, err = d.Exec("INSERT INTO user_stats (user_id) VALUES ($1) ON CONFLICT DO NOTHING", userID)
		if err != nil {
			return err
		}

		_, err = d.Exec(
			`UPDATE user_stats SET 
				games_played = games_played + 1,
                games_won = games_won + CASE WHEN $2 THEN 1 ELSE 0 END,
                current_streak = CASE WHEN $2 THEN current_streak + 1 ELSE 0 END,
                max_streak = GREATEST(max_streak, CASE WHEN $2 THEN current_streak + 1 ELSE 0 END),
				last_played = NOW()
			WHERE user_id = $1`,
			userID, won,
		)
	} else {
		_, err = d.Exec(
			`UPDATE user_stats SET 
				games_played = games_played + 1,
				last_played = NOW()
			WHERE user_id = $1`,
			userID,
		)
	}
	return err
}

func (d *Database) GetWOTD() (string, error) {
	// Use date as seed for deterministic daily word
	now := time.Now()
	seed := now.Year()*10000 + int(now.Month())*100 + int(now.Day())
	seedStr := fmt.Sprintf("%d", seed)
	hash := sha256.Sum256([]byte(seedStr))
	idx := int(hash[0]) % len(validWords)
	return validWords[idx], nil
}

func (d *Database) GetWOTDCount() int {
	// Count games played for today's word
	// This would need proper date handling - simplified here
	return 0
}

func (d *Database) HasPlayedWOTDToday(userID int) (bool, error) {
	now := time.Now()
	y, m, day := now.Date()
	loc := now.Location()
	start := time.Date(y, m, day, 0, 0, 0, 0, loc)
	end := start.Add(24 * time.Hour)

	var count int
	err := d.QueryRow(
		`SELECT COUNT(1)
         FROM games
         WHERE user_id = $1 AND game_type = 'wotd' AND played_at >= $2 AND played_at < $3`,
		userID, start, end,
	).Scan(&count)
	if err != nil {
		return false, err
	}

	return count > 0, nil
}

func (d *Database) GetHistory(userID int, limit int) ([]GameResult, error) {
	rows, err := d.Query(
		`SELECT word, attempts, won, guesses, played_at, game_type 
		 FROM games WHERE user_id = $1 ORDER BY played_at DESC LIMIT $2`,
		userID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []GameResult
	for rows.Next() {
		var g GameResult
		var guesses pq.StringArray
		var gameType string
		err := rows.Scan(&g.Word, &g.Attempts, &g.Won, &guesses, &g.Stats.LastPlayed, &gameType)
		if err != nil {
			continue
		}
		g.Guesses = append([]string(nil), guesses...)
		g.IsWOTD = strings.EqualFold(strings.TrimSpace(gameType), "wotd")
		results = append(results, g)
	}
	return results, rows.Err()
}

func guestStatsFromHistory(history []GuestHistoryEntry) UserStats {
	stats := UserStats{}
	stats.GamesPlayed = len(history)
	for _, game := range history {
		if game.Won {
			stats.GamesWon++
		}
	}
	return stats
}

// ==================== SESSION MANAGEMENT ====================

func randomTokenHex(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func signSessionID(sessionID string) string {
	mac := hmac.New(sha256.New, []byte(appCfg.App.SecretKey))
	mac.Write([]byte(sessionID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func makeAuthToken(sessionID string) string {
	return sessionID + "." + signSessionID(sessionID)
}

func parseAuthToken(token string) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	expected := signSessionID(parts[0])
	if subtle.ConstantTimeCompare([]byte(expected), []byte(parts[1])) != 1 {
		return "", false
	}
	return parts[0], true
}

func createSession(userID int, username string) (string, error) {
	sessionID, err := randomTokenHex(24)
	if err != nil {
		return "", err
	}

	_, err = appDB.Exec(
		`INSERT INTO user_sessions (id, user_id, username, is_guest, guest_history, expires_at)
         VALUES ($1, $2, $3, FALSE, '[]'::jsonb, $4)`,
		sessionID,
		userID,
		username,
		time.Now().Add(365*24*time.Hour),
	)
	if err != nil {
		return "", err
	}

	return makeAuthToken(sessionID), nil
}

func createGuestSession() (string, error) {
	sessionID, err := randomTokenHex(24)
	if err != nil {
		return "", err
	}

	_, err = appDB.Exec(
		`INSERT INTO user_sessions (id, user_id, username, is_guest, guest_history, expires_at)
         VALUES ($1, NULL, 'guest', TRUE, '[]'::jsonb, $2)`,
		sessionID,
		time.Now().Add(7*24*time.Hour),
	)
	if err != nil {
		return "", err
	}

	return makeAuthToken(sessionID), nil
}

func loadSessionByToken(token string) (*SessionInfo, string) {
	sessionID, ok := parseAuthToken(strings.TrimSpace(token))
	if !ok {
		return nil, ""
	}

	return loadSessionByID(sessionID)
}

func loadSessionByID(sessionID string) (*SessionInfo, string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, ""
	}

	var info SessionInfo
	var userID sql.NullInt64
	var guestHistoryRaw []byte
	err := appDB.QueryRow(
		`SELECT user_id, username, is_guest, expires_at, COALESCE(guest_history, '[]'::jsonb)
         FROM user_sessions WHERE id = $1`,
		sessionID,
	).Scan(&userID, &info.Username, &info.IsGuest, &info.ExpiresAt, &guestHistoryRaw)
	if err == sql.ErrNoRows {
		return nil, ""
	}
	if err != nil {
		log.Printf("Failed to load session: %v", err)
		return nil, ""
	}

	if time.Now().After(info.ExpiresAt) {
		_, _ = appDB.Exec("DELETE FROM user_sessions WHERE id = $1", sessionID)
		return nil, ""
	}

	if userID.Valid {
		info.UserID = int(userID.Int64)
	}
	if len(guestHistoryRaw) > 0 {
		_ = json.Unmarshal(guestHistoryRaw, &info.GuestHistory)
	}

	return &info, sessionID
}

func validateSession(token string) *SessionInfo {
	info, _ := loadSessionByToken(token)
	return info
}

var verboseAuthLogging = false

func redactToken(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "<empty>"
	}
	if len(t) <= 10 {
		return t
	}
	return t[:6] + "..." + t[len(t)-4:]
}

func redactHost(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return "<empty>"
	}
	if len(h) > 120 {
		return h[:120] + "..."
	}
	return h
}

func authLogf(format string, args ...interface{}) {
	if !verboseAuthLogging {
		return
	}
	log.Printf("[AUTHDBG] "+format, args...)
}

func sessionTokenCandidates(r *http.Request) []string {
	if r == nil {
		return nil
	}

	seen := make(map[string]struct{})
	add := func(raw string, out []string) []string {
		t := strings.TrimSpace(raw)
		if t == "" {
			return out
		}
		if _, ok := seen[t]; ok {
			return out
		}
		seen[t] = struct{}{}
		return append(out, t)
	}

	candidates := make([]string, 0, 4)
	candidates = add(r.Header.Get("X-Session-Token"), candidates)
	for _, c := range r.Cookies() {
		if c.Name == "foxle_session" {
			candidates = add(c.Value, candidates)
		}
	}

	redacted := make([]string, 0, len(candidates))
	for _, t := range candidates {
		redacted = append(redacted, redactToken(t))
	}
	authLogf("sessionTokenCandidates path=%s method=%s candidates=%v", r.URL.Path, r.Method, redacted)

	return candidates
}

func resolveSessionFromRequest(r *http.Request) (*SessionInfo, string, string) {
	csrfHeader := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	authLogf("resolveSessionFromRequest path=%s method=%s csrfHeader=%s", r.URL.Path, r.Method, redactToken(csrfHeader))
	if csrfHeader != "" {
		for _, token := range sessionTokenCandidates(r) {
			info, sessionID := loadSessionByToken(token)
			if sessionID == "" {
				authLogf("resolveSessionFromRequest candidate invalid token=%s", redactToken(token))
				continue
			}
			expected := csrfTokenForSession(sessionID)
			if subtle.ConstantTimeCompare([]byte(csrfHeader), []byte(expected)) == 1 {
				authLogf("resolveSessionFromRequest selected by csrf token=%s sessionID=%s guest=%v userID=%d", redactToken(token), redactToken(sessionID), info != nil && info.IsGuest, func() int {
					if info == nil {
						return 0
					}
					return info.UserID
				}())
				return info, sessionID, token
			}
			authLogf("resolveSessionFromRequest csrf mismatch token=%s sessionID=%s", redactToken(token), redactToken(sessionID))
		}
	}

	for _, token := range sessionTokenCandidates(r) {
		info, sessionID := loadSessionByToken(token)
		if sessionID != "" {
			authLogf("resolveSessionFromRequest selected fallback token=%s sessionID=%s guest=%v userID=%d", redactToken(token), redactToken(sessionID), info != nil && info.IsGuest, func() int {
				if info == nil {
					return 0
				}
				return info.UserID
			}())
			return info, sessionID, token
		}
		authLogf("resolveSessionFromRequest fallback invalid token=%s", redactToken(token))
	}

	if csrfHeader != "" {
		rows, err := appDB.Query(`SELECT id FROM user_sessions WHERE expires_at > NOW()`)
		if err != nil {
			authLogf("resolveSessionFromRequest csrf-db-scan query error: %v", err)
		} else {
			defer rows.Close()
			checked := 0
			for rows.Next() {
				var sid string
				if scanErr := rows.Scan(&sid); scanErr != nil {
					continue
				}
				checked++
				expected := csrfTokenForSession(sid)
				if subtle.ConstantTimeCompare([]byte(csrfHeader), []byte(expected)) == 1 {
					info, sessionID := loadSessionByID(sid)
					if sessionID != "" {
						authLogf("resolveSessionFromRequest selected by csrf-db-scan sessionID=%s checked=%d", redactToken(sessionID), checked)
						return info, sessionID, ""
					}
				}
			}
			authLogf("resolveSessionFromRequest csrf-db-scan no match checked=%d", checked)
		}
	}

	authLogf("resolveSessionFromRequest no valid session token")

	return nil, "", ""
}

func deleteSession(token string) {
	sessionID, ok := parseAuthToken(strings.TrimSpace(token))
	if !ok {
		return
	}
	_, _ = appDB.Exec("DELETE FROM user_sessions WHERE id = $1", sessionID)
}

func updateGuestHistory(sessionID string, history []GuestHistoryEntry) {
	raw, err := json.Marshal(history)
	if err != nil {
		return
	}
	_, _ = appDB.Exec("UPDATE user_sessions SET guest_history = $1 WHERE id = $2", raw, sessionID)
}

func createGameSession(sessionID, word string, isWOTD bool) (string, error) {
	gameID, err := randomTokenHex(24)
	if err != nil {
		return "", err
	}

	_, err = appDB.Exec(
		`INSERT INTO game_sessions (id, session_id, word, is_wotd, attempts, guesses, results, completed, won, saved, expires_at)
         VALUES ($1, $2, $3, $4, 0, ARRAY[]::TEXT[], '[]'::jsonb, FALSE, FALSE, FALSE, $5)`,
		gameID,
		sessionID,
		word,
		isWOTD,
		time.Now().Add(7*24*time.Hour),
	)
	if err != nil {
		return "", err
	}

	return gameID, nil
}

func getGameSession(sessionID, gameID string) *GameSession {
	var gs GameSession
	var guesses pq.StringArray
	var resultsRaw []byte
	var expiresAt time.Time

	err := appDB.QueryRow(
		`SELECT word, is_wotd, attempts, COALESCE(guesses, ARRAY[]::TEXT[]), COALESCE(results, '[]'::jsonb), completed, won, saved, expires_at
         FROM game_sessions WHERE id = $1 AND session_id = $2`,
		gameID,
		sessionID,
	).Scan(&gs.Word, &gs.IsWOTD, &gs.Attempts, &guesses, &resultsRaw, &gs.Completed, &gs.Won, &gs.Saved, &expiresAt)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		log.Printf("Failed to load game session: %v", err)
		return nil
	}

	if time.Now().After(expiresAt) {
		_, _ = appDB.Exec("DELETE FROM game_sessions WHERE id = $1", gameID)
		return nil
	}

	gs.Guesses = append([]string(nil), guesses...)
	if len(resultsRaw) > 0 {
		_ = json.Unmarshal(resultsRaw, &gs.Results)
	}
	return &gs
}

func latestGameTokenForSession(sessionID string) string {
	if strings.TrimSpace(sessionID) == "" {
		return ""
	}

	var gameID string
	err := appDB.QueryRow(
		`SELECT id FROM game_sessions
         WHERE session_id = $1 AND expires_at > NOW()
         ORDER BY updated_at DESC, expires_at DESC
         LIMIT 1`,
		sessionID,
	).Scan(&gameID)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(gameID)
}

func resolveGameTokenFromRequest(r *http.Request, sessionID string) string {
	if r != nil {
		if cookie, err := r.Cookie("foxle_game"); err == nil {
			if token := strings.TrimSpace(cookie.Value); token != "" {
				return token
			}
		}
	}

	token := latestGameTokenForSession(sessionID)
	if token != "" {
		authLogf("resolveGameTokenFromRequest using latest game token sessionID=%s token=%s", redactToken(sessionID), redactToken(token))
	}
	return token
}

func setGameSession(sessionID, gameID, word string, isWOTD bool) {
	_, _ = appDB.Exec(
		`UPDATE game_sessions
         SET word = $1, is_wotd = $2, attempts = 0, guesses = ARRAY[]::TEXT[], results = '[]'::jsonb,
             completed = FALSE, won = FALSE, saved = FALSE, expires_at = $3, updated_at = NOW()
         WHERE id = $4 AND session_id = $5`,
		word,
		isWOTD,
		time.Now().Add(7*24*time.Hour),
		gameID,
		sessionID,
	)
}

func persistGameSession(sessionID, gameID string, gs *GameSession) {
	resultsRaw, err := json.Marshal(gs.Results)
	if err != nil {
		return
	}
	_, _ = appDB.Exec(
		`UPDATE game_sessions
         SET attempts = $1, guesses = $2, results = $3, completed = $4, won = $5, saved = $6, updated_at = NOW()
         WHERE id = $7 AND session_id = $8`,
		gs.Attempts,
		pq.Array(gs.Guesses),
		resultsRaw,
		gs.Completed,
		gs.Won,
		gs.Saved,
		gameID,
		sessionID,
	)
}

func randomWord() (string, error) {
	idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(validWords))))
	if err != nil {
		return "", err
	}
	return validWords[idx.Int64()], nil
}

// ==================== PASSWORD ====================

func hashPassword(password string) (string, error) {
	hashed, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hashed), nil
}

func verifyPassword(password, hash string) bool {
	hash = strings.TrimSpace(hash)
	return strings.HasPrefix(hash, "$2") && bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// ==================== WORD VALIDATION ====================

func isValidWord(word string) bool {
	return validWordSet[strings.ToLower(word)]
}

func evaluateGuess(guess, word string) []int {
	result := make([]int, len(guess))
	wordRune := []rune(word)
	guessRune := []rune(guess)

	// First pass: greens
	for i := range guessRune {
		if guessRune[i] == wordRune[i] {
			result[i] = 2
			wordRune[i] = -1
			guessRune[i] = -1
		}
	}

	// Second pass: yellows
	for i := range guessRune {
		if guessRune[i] == -1 {
			continue
		}
		for j := range wordRune {
			if wordRune[j] == guessRune[i] {
				result[i] = 1
				wordRune[j] = -1
				break
			}
		}
	}

	return result
}

// ==================== HTML TEMPLATES ====================

const htmlTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0, maximum-scale=1.0, user-scalable=no">
    <meta name="apple-mobile-web-app-capable" content="yes">
    <meta name="mobile-web-app-capable" content="yes">
    <title>{{.AppName}}</title>
    <style>
        :root {
            --fox-orange: #E8751A;
            --fox-dark-orange: #C45E0A;
            --fox-red: #D44A1A;
            --fox-brown: #8B4513;
            --fox-light-brown: #A0522D;
            --fox-cream: #FFF8F0;
            --fox-dark: #2C1810;
            --fox-gray: #4A4A4A;
            --fox-light-gray: #D3D3D3;
            --fox-green: #538D4E;
            --fox-yellow: #B59F3B;
            --fox-gold: #FFD700;
            --fox-bg: #1A0F0A;
            --fox-card: #2C1810;
            --fox-input: #3D2B1F;
            --fox-border: #5A3A28;
            --fox-text: #FFF8F0;
            --fox-subtle: #A09080;
            --tile-size: min(65px, calc((100vw - 40px) / 7));
            --key-size: min(52px, calc((100vw - 40px) / 29));
        }

        * {
            margin: 0;
            padding: 0;
            box-sizing: border-box;
        }

        body {
            font-family: 'Segoe UI', -apple-system, BlinkMacSystemFont, 'Helvetica Neue', sans-serif;
            background: var(--fox-bg);
            color: var(--fox-text);
            min-height: 100vh;
            min-height: 100dvh;
            display: flex;
            flex-direction: column;
            align-items: center;
            overflow-x: hidden;
            -webkit-tap-highlight-color: transparent;
        }

        /* Header */
        .header {
            width: 100%;
            max-width: 520px;
            display: flex;
            justify-content: space-between;
            align-items: center;
            padding: 12px 16px;
            border-bottom: 1px solid var(--fox-border);
            position: relative;
        }

        .logo {
            display: flex;
            align-items: center;
            gap: 8px;
        }

        .logo-icon {
            font-size: 28px;
            filter: drop-shadow(0 0 6px rgba(232, 117, 26, 0.5));
        }

        .logo-text {
            font-size: 24px;
            font-weight: 800;
            background: linear-gradient(135deg, var(--fox-orange), var(--fox-red));
            -webkit-background-clip: text;
            -webkit-text-fill-color: transparent;
            background-clip: text;
            letter-spacing: 2px;
        }

        .header-actions {
            display: flex;
            gap: 8px;
        }

        .header-btn {
            background: none;
            border: none;
            color: var(--fox-subtle);
            font-size: 20px;
            cursor: pointer;
            padding: 8px;
            border-radius: 8px;
            transition: all 0.2s;
        }

        .header-btn:hover {
            color: var(--fox-orange);
            background: rgba(232, 117, 26, 0.1);
        }

        /* Status Bar */
        .status-bar {
            width: 100%;
            max-width: 520px;
            display: flex;
            justify-content: center;
            align-items: center;
            padding: 8px 16px;
            gap: 12px;
        }

        .status-badge {
            display: flex;
            align-items: center;
            gap: 6px;
            padding: 4px 12px;
            border-radius: 20px;
            font-size: 13px;
            font-weight: 600;
        }

        .badge-wotd {
            background: linear-gradient(135deg, rgba(232, 117, 26, 0.2), rgba(212, 74, 26, 0.2));
            border: 1px solid rgba(232, 117, 26, 0.3);
            color: var(--fox-orange);
        }

        .badge-practice {
            background: rgba(83, 141, 78, 0.2);
            border: 1px solid rgba(83, 141, 78, 0.3);
            color: var(--fox-green);
        }

        .badge-stats {
            background: rgba(255, 215, 0, 0.15);
            border: 1px solid rgba(255, 215, 0, 0.2);
            color: var(--fox-gold);
        }

        /* Game Container */
        .game-container {
            width: 100%;
            max-width: 520px;
            display: flex;
            flex-direction: column;
            align-items: center;
            padding: 16px;
            flex: 1;
        }

        /* Grid */
        .grid {
            display: flex;
            flex-direction: column;
            gap: 6px;
            margin-bottom: 20px;
        }

        .row {
            display: flex;
            gap: 6px;
        }

        .tile {
            width: var(--tile-size);
            height: var(--tile-size);
            border: 2px solid var(--fox-border);
            border-radius: 8px;
            display: flex;
            justify-content: center;
            align-items: center;
            font-size: calc(var(--tile-size) * 0.55);
            font-weight: 800;
            text-transform: uppercase;
            transition: all 0.15s ease;
            background: var(--fox-card);
            color: var(--fox-text);
            user-select: none;
            -webkit-user-select: none;
        }

        .tile.filled {
            border-color: var(--fox-orange);
            animation: pop 0.1s ease;
            background: var(--fox-input);
        }

        .tile.correct {
            background: var(--fox-green);
            border-color: var(--fox-green);
            color: white;
        }

        .tile.present {
            background: var(--fox-yellow);
            border-color: var(--fox-yellow);
            color: white;
        }

        .tile.absent {
            background: var(--fox-gray);
            border-color: var(--fox-gray);
            color: white;
        }

        .tile.flip {
            animation: flip 0.5s ease;
        }

        .tile.shake {
            animation: shake 0.5s ease;
        }

        .tile.bounce {
            animation: bounce 0.6s ease;
        }

        @keyframes pop {
            0% { transform: scale(1); }
            50% { transform: scale(1.12); }
            100% { transform: scale(1); }
        }

        @keyframes flip {
            0% { transform: rotateX(0); }
            50% { transform: rotateX(90deg); }
            100% { transform: rotateX(0); }
        }

        @keyframes shake {
            0%, 100% { transform: translateX(0); }
            20% { transform: translateX(-6px); }
            40% { transform: translateX(6px); }
            60% { transform: translateX(-4px); }
            80% { transform: translateX(4px); }
        }

        @keyframes bounce {
            0%, 100% { transform: translateY(0); }
            30% { transform: translateY(-20px); }
            50% { transform: translateY(0); }
            70% { transform: translateY(-8px); }
        }

        /* Keyboard */
        .keyboard {
            width: 100%;
            max-width: 520px;
            padding: 0 4px 16px;
            touch-action: manipulation;
        }

        .kb-row {
            display: flex;
            justify-content: center;
            gap: 5px;
            margin-bottom: 6px;
        }

        .key {
            flex: 1 1 0;
            height: var(--key-size);
            min-width: 0;
            padding: 0 6px;
            border: none;
            border-radius: 6px;
            background: var(--fox-input);
            color: var(--fox-text);
            font-size: calc(var(--key-size) * 0.42);
            font-weight: 700;
            cursor: pointer;
            display: flex;
            justify-content: center;
            align-items: center;
            text-transform: uppercase;
            transition: all 0.15s ease;
            user-select: none;
            -webkit-user-select: none;
            -webkit-tap-highlight-color: transparent;
            box-shadow: 0 2px 0 var(--fox-border);
        }

        .key:active {
            transform: translateY(2px);
            box-shadow: none;
        }

        .key.wide {
            flex: 1.5 1 0;
            font-size: calc(var(--key-size) * 0.35);
        }

        .key.correct {
            background: var(--fox-green);
            box-shadow: 0 2px 0 #3A6B38;
        }

        .key.present {
            background: var(--fox-yellow);
            box-shadow: 0 2px 0 #8B7A2E;
        }

        .key.absent {
            background: var(--fox-gray);
            box-shadow: 0 2px 0 #3A3A3A;
        }

        /* Trophy Card */
        .trophy-overlay {
            display: none;
            position: fixed;
            inset: 0;
            background: rgba(0, 0, 0, 0.85);
            z-index: 100;
            justify-content: center;
            align-items: center;
            padding: 20px;
            animation: fadeIn 0.3s ease;
        }

        .trophy-overlay.show {
            display: flex;
        }

        @keyframes fadeIn {
            from { opacity: 0; }
            to { opacity: 1; }
        }

        .trophy-card {
            background: linear-gradient(145deg, #2C1810, #3D2B1F);
            border-radius: 20px;
            padding: 30px;
            max-width: 380px;
            width: 100%;
            text-align: center;
            position: relative;
            overflow: hidden;
            border: 2px solid var(--fox-orange);
            box-shadow: 0 0 60px rgba(232, 117, 26, 0.3), 0 20px 60px rgba(0, 0, 0, 0.5);
            animation: cardAppear 0.5s ease;
        }

        @keyframes cardAppear {
            0% { transform: scale(0.5) rotateY(90deg); opacity: 0; }
            100% { transform: scale(1) rotateY(0); opacity: 1; }
        }

        .trophy-card::before {
            content: '';
            position: absolute;
            top: -50%;
            left: -50%;
            width: 200%;
            height: 200%;
            background: conic-gradient(from 0deg, transparent, rgba(232, 117, 26, 0.1), transparent, rgba(255, 215, 0, 0.1), transparent);
            animation: rotate 4s linear infinite;
        }

        @keyframes rotate {
            to { transform: rotate(360deg); }
        }

        .trophy-content {
            position: relative;
            z-index: 1;
        }

        .trophy-icon {
            font-size: 64px;
            margin-bottom: 10px;
            animation: trophyBounce 1s ease infinite;
        }

        @keyframes trophyBounce {
            0%, 100% { transform: translateY(0) rotate(0deg); }
            25% { transform: translateY(-10px) rotate(-5deg); }
            75% { transform: translateY(-10px) rotate(5deg); }
        }

        .trophy-title {
            font-size: 28px;
            font-weight: 800;
            background: linear-gradient(135deg, var(--fox-gold), var(--fox-orange), var(--fox-red));
            -webkit-background-clip: text;
            -webkit-text-fill-color: transparent;
            background-clip: text;
            margin-bottom: 6px;
        }

        .trophy-subtitle {
            color: var(--fox-subtle);
            font-size: 14px;
            margin-bottom: 20px;
        }

        .trophy-stars {
            display: flex;
            justify-content: center;
            gap: 8px;
            margin-bottom: 20px;
        }

        .star {
            font-size: 32px;
            opacity: 0;
            animation: starPop 0.4s ease forwards;
        }

        .star:nth-child(1) { animation-delay: 0.3s; }
        .star:nth-child(2) { animation-delay: 0.5s; }
        .star:nth-child(3) { animation-delay: 0.7s; }

        @keyframes starPop {
            0% { opacity: 0; transform: scale(0) rotate(-180deg); }
            60% { transform: scale(1.3) rotate(10deg); }
            100% { opacity: 1; transform: scale(1) rotate(0deg); }
        }

        .trophy-grid {
            display: flex;
            flex-direction: column;
            gap: 4px;
            margin: 16px 0;
            padding: 12px;
            background: rgba(0, 0, 0, 0.3);
            border-radius: 12px;
        }

        .trophy-row {
            display: flex;
            gap: 4px;
            justify-content: center;
        }

        .trophy-tile {
            width: 36px;
            height: 36px;
            border-radius: 6px;
            display: flex;
            justify-content: center;
            align-items: center;
            font-weight: 800;
            font-size: 16px;
            color: white;
            text-transform: uppercase;
        }

        .trophy-tile.correct { background: var(--fox-green); }
        .trophy-tile.present { background: var(--fox-yellow); }
        .trophy-tile.absent { background: var(--fox-gray); }

        .trophy-stats {
            display: grid;
            grid-template-columns: repeat(4, 1fr);
            gap: 8px;
            margin: 16px 0;
        }

        .trophy-stat {
            text-align: center;
        }

        .trophy-stat-value {
            font-size: 24px;
            font-weight: 800;
            color: var(--fox-orange);
        }

        .trophy-stat-label {
            font-size: 10px;
            color: var(--fox-subtle);
            text-transform: uppercase;
        }

        .trophy-decoration {
            position: absolute;
            font-size: 20px;
            opacity: 0.6;
            animation: float 3s ease-in-out infinite;
        }

        .trophy-decoration:nth-child(1) { top: 10px; left: 15px; animation-delay: 0s; }
        .trophy-decoration:nth-child(2) { top: 10px; right: 15px; animation-delay: 0.5s; }
        .trophy-decoration:nth-child(3) { bottom: 10px; left: 20px; animation-delay: 1s; }
        .trophy-decoration:nth-child(4) { bottom: 10px; right: 20px; animation-delay: 1.5s; }

        @keyframes float {
            0%, 100% { transform: translateY(0) rotate(0deg); }
            50% { transform: translateY(-5px) rotate(10deg); }
        }

        .trophy-close {
            margin-top: 16px;
            padding: 12px 32px;
            border: none;
            border-radius: 12px;
            background: linear-gradient(135deg, var(--fox-orange), var(--fox-red));
            color: white;
            font-size: 16px;
            font-weight: 700;
            cursor: pointer;
            transition: all 0.2s;
        }

        .trophy-close:hover {
            transform: translateY(-2px);
            box-shadow: 0 6px 20px rgba(232, 117, 26, 0.4);
        }

        /* Confetti */
        .confetti-container {
            position: fixed;
            inset: 0;
            pointer-events: none;
            z-index: 101;
            overflow: hidden;
        }

        .confetti {
            position: absolute;
            width: 10px;
            height: 10px;
            opacity: 0;
        }

        @keyframes confettiFall {
            0% { opacity: 1; transform: translateY(-10vh) rotate(0deg); }
            100% { opacity: 0; transform: translateY(110vh) rotate(720deg); }
        }

        /* Login Modal */
        .modal-overlay {
            display: none;
            position: fixed;
            inset: 0;
            background: rgba(0, 0, 0, 0.7);
            z-index: 90;
            justify-content: center;
            align-items: center;
            padding: 20px;
        }

        .modal-overlay.show {
            display: flex;
        }

        .modal {
            background: var(--fox-card);
            border-radius: 16px;
            padding: 24px;
            max-width: 360px;
            width: 100%;
            border: 1px solid var(--fox-border);
        }

        .modal h3 {
            text-align: center;
            margin-bottom: 16px;
            color: var(--fox-orange);
        }

        .modal input {
            width: 100%;
            padding: 12px;
            border: 1px solid var(--fox-border);
            border-radius: 8px;
            background: var(--fox-input);
            color: var(--fox-text);
            font-size: 16px;
            margin-bottom: 12px;
            outline: none;
        }

        .modal input:focus {
            border-color: var(--fox-orange);
        }

        .modal-btn {
            width: 100%;
            padding: 12px;
            border: none;
            border-radius: 8px;
            background: linear-gradient(135deg, var(--fox-orange), var(--fox-red));
            color: white;
            font-size: 16px;
            font-weight: 700;
            cursor: pointer;
            margin-bottom: 8px;
        }

        .modal-btn.secondary {
            background: var(--fox-input);
            color: var(--fox-subtle);
        }

        /* History Panel */
        .history-panel {
            display: none;
            position: fixed;
            inset: 0;
            background: rgba(0, 0, 0, 0.8);
            z-index: 80;
            justify-content: center;
            align-items: flex-end;
            padding: 20px;
        }

        .history-panel.show {
            display: flex;
        }

        .history-content {
            background: var(--fox-card);
            border-radius: 20px 20px 0 0;
            padding: 24px;
            max-width: 520px;
            width: 100%;
            max-height: 70vh;
            overflow-y: auto;
            border-top: 2px solid var(--fox-orange);
        }

        .history-content h3 {
            color: var(--fox-orange);
            margin-bottom: 16px;
            display: flex;
            justify-content: space-between;
            align-items: center;
        }

        .history-item {
            padding: 12px;
            background: rgba(0, 0, 0, 0.2);
            border-radius: 10px;
            margin-bottom: 8px;
        }

        .history-item-header {
            display: flex;
            justify-content: space-between;
            align-items: center;
            margin-bottom: 8px;
        }

        .history-item-header .date {
            font-size: 12px;
            color: var(--fox-subtle);
        }

        .history-item-header .result {
            font-size: 12px;
            font-weight: 700;
            padding: 2px 8px;
            border-radius: 10px;
        }

        .result.win { background: rgba(83, 141, 78, 0.3); color: var(--fox-green); }
        .result.lose { background: rgba(74, 74, 74, 0.3); color: var(--fox-gray); }

        .history-guesses {
            display: flex;
            flex-direction: column;
            gap: 3px;
        }

        .history-guess {
            display: flex;
            gap: 2px;
        }

        .history-tile {
            width: 28px;
            height: 28px;
            border-radius: 4px;
            display: flex;
            justify-content: center;
            align-items: center;
            font-size: 12px;
            font-weight: 700;
            color: white;
            text-transform: uppercase;
        }

        /* Toast */
        .toast {
            position: fixed;
            top: 80px;
            left: 50%;
            transform: translateX(-50%) translateY(-20px);
            background: var(--fox-text);
            color: var(--fox-dark);
            padding: 12px 24px;
            border-radius: 12px;
            font-weight: 700;
            font-size: 14px;
            z-index: 200;
            opacity: 0;
            transition: all 0.3s ease;
            pointer-events: none;
            box-shadow: 0 10px 30px rgba(0, 0, 0, 0.3);
        }

        .toast.show {
            opacity: 1;
            transform: translateX(-50%) translateY(0);
        }

        /* Orientation Guard */
        .orientation-lock {
            display: none;
            position: fixed;
            inset: 0;
            background: radial-gradient(circle at 50% 30%, #3a2418 0%, var(--fox-bg) 65%);
            z-index: 400;
            align-items: center;
            justify-content: center;
            text-align: center;
            padding: 24px;
        }

        .orientation-lock-card {
            max-width: 320px;
            border: 1px solid var(--fox-border);
            background: rgba(44, 24, 16, 0.95);
            border-radius: 14px;
            padding: 20px;
            box-shadow: 0 16px 40px rgba(0, 0, 0, 0.45);
        }

        .orientation-lock-icon {
            font-size: 34px;
            margin-bottom: 10px;
        }

        .orientation-lock-title {
            font-size: 18px;
            font-weight: 800;
            color: var(--fox-text);
            margin-bottom: 8px;
        }

        .orientation-lock-text {
            color: var(--fox-subtle);
            font-size: 13px;
            line-height: 1.4;
        }

        /* Footer */
        .footer {
            width: 100%;
            text-align: center;
            padding: 16px;
            color: var(--fox-subtle);
            font-size: 12px;
            border-top: 1px solid var(--fox-border);
        }

        /* Responsive */
        @media (min-width: 768px) {
            .game-container {
                padding: 32px;
            }
            .grid {
                margin-bottom: 32px;
            }

            .key {
                flex: 0 1 auto;
                min-width: calc(var(--key-size) * 0.85);
            }

            .key.wide {
                flex: 0 1 auto;
                min-width: calc(var(--key-size) * 1.6);
            }
        }

        @media (max-width: 767px) {
            :root {
                --tile-size: clamp(36px, 5.6vh, 54px);
                --key-size: clamp(44px, 6.6vh, 58px);
            }

            .trophy-overlay {
                padding: max(5vh, 16px) max(8vw, 16px);
                overflow-y: auto;
            }

            .trophy-card {
                width: 100%;
                max-width: calc(100vw - max(16vw, 32px));
                max-height: calc(100dvh - max(10vh, 32px));
                padding: clamp(18px, 4.8vw, 26px);
                overflow-y: auto;
            }

            .trophy-stats {
                grid-template-columns: repeat(2, 1fr);
            }

            body {
                height: 100dvh;
                overflow-y: hidden;
            }

            .header {
                padding: 8px 12px;
            }

            .status-bar {
                padding: 4px 12px;
                gap: 8px;
            }

            .status-badge {
                padding: 4px 10px;
                font-size: 12px;
            }

            .game-container {
                flex: 0 0 auto;
                padding: 6px 10px 4px;
            }

            .grid {
                gap: 4px;
                margin-bottom: 8px;
            }

            .row {
                gap: 4px;
            }

            .keyboard {
                padding: 0 8px calc(8px + env(safe-area-inset-bottom));
            }

            .kb-row {
                gap: 4px;
                margin-bottom: 4px;
            }

            .footer {
                display: none;
            }
        }

        @media (max-height: 600px) {
            :root {
                --tile-size: clamp(34px, 5.3vh, 48px);
                --key-size: clamp(38px, 6.2vh, 52px);
            }

            .status-bar {
                padding-top: 4px;
                padding-bottom: 4px;
            }

            .grid {
                margin-bottom: 8px;
            }

            .footer {
                display: none;
            }
        }

        @media (max-width: 767px) and (orientation: landscape) and (max-height: 520px) {
            .orientation-lock {
                display: flex;
            }
        }

        /* Scrollbar */
        ::-webkit-scrollbar { width: 6px; }
        ::-webkit-scrollbar-track { background: transparent; }
        ::-webkit-scrollbar-thumb { background: var(--fox-border); border-radius: 3px; }
    </style>
</head>
<body>
    <div class="orientation-lock" id="orientationLock">
        <div class="orientation-lock-card">
            <div class="orientation-lock-icon">📱</div>
            <div class="orientation-lock-title">Rotate to portrait</div>
            <div class="orientation-lock-text">This screen needs more vertical room. Turn your phone upright to keep the board and keyboard fully usable.</div>
        </div>
    </div>

    <!-- Header -->
    <div class="header">
        <div class="logo">
            <span class="logo-icon">🦊</span>
            <span class="logo-text">{{.AppName}}</span>
        </div>
        <div class="header-actions">
            <button class="header-btn" onclick="showHistory()" title="History">📊</button>
            <button class="header-btn" onclick="showLogin()" title="Profile">👤</button>
        </div>
    </div>

    <!-- Status Bar -->
    <div class="status-bar">
        <span class="status-badge {{if .IsWOTD}}badge-wotd{{else}}badge-practice{{end}}" id="gameTypeBadge">
            <span id="badgeIcon">{{if .IsWOTD}}⭐{{else}}🎯{{end}}</span>
            <span id="badgeText">{{if .IsWOTD}}Word of the Day{{else}}Practice Mode{{end}}</span>
        </span>
        <span class="status-badge badge-stats">
            <span>🔥</span>
            <span id="streakDisplay">{{.Stats.CurrentStreak}}</span>
        </span>
    </div>

    <!-- Game -->
    <div class="game-container">
        <div class="grid" id="grid"></div>
    </div>

    <!-- Keyboard -->
    <div class="keyboard" id="keyboard"></div>

    <!-- Trophy Overlay -->
    <div class="trophy-overlay" id="trophyOverlay" onclick="closeTrophyOnBackdrop(event)">
        <div class="trophy-card">
            <span class="trophy-decoration">🦊</span>
            <span class="trophy-decoration">🌟</span>
            <span class="trophy-decoration">🎉</span>
            <span class="trophy-decoration">✨</span>
            <div class="trophy-content">
                <div class="trophy-icon" id="endGameIcon">🏆</div>
                <div class="trophy-title" id="endGameTitle">Congratulations!</div>
                <div class="trophy-subtitle" id="trophySubtitle">You guessed the word!</div>
                <div class="trophy-stars" id="trophyStars">
                    <span class="star">⭐</span>
                    <span class="star">⭐</span>
                    <span class="star">⭐</span>
                </div>
                <div class="trophy-stats">
                    <div class="trophy-stat">
                        <div class="trophy-stat-value" id="statPlayed">0</div>
                        <div class="trophy-stat-label">Played</div>
                    </div>
                    <div class="trophy-stat">
                        <div class="trophy-stat-value" id="statWon">0</div>
                        <div class="trophy-stat-label">Won</div>
                    </div>
                </div>
                <div class="trophy-grid" id="trophyGrid"></div>
                <button class="trophy-close" onclick="closeTrophy()">Continue Playing 🎮</button>
            </div>
        </div>
    </div>

    <!-- Confetti -->
    <div class="confetti-container" id="confettiContainer"></div>

    <!-- Login Modal -->
    <div class="modal-overlay" id="loginModal" onclick="closeLoginOnBackdrop(event)">
        <div class="modal">
            <h3>🦊 Login / Create Account</h3>
            <input type="text" id="usernameInput" placeholder="Enter username..." maxlength="30" autofocus>
            <input type="password" id="passwordInput" placeholder="Enter password..." maxlength="72">
            <button class="modal-btn" onclick="doLogin()">Login / Create</button>
            <button class="modal-btn secondary" onclick="closeLogin()">Cancel</button>
        </div>
    </div>

    <!-- History Panel -->
    <div class="history-panel" id="historyPanel" onclick="closeHistory(event)">
        <div class="history-content" onclick="event.stopPropagation()">
            <h3>
                📊 Game History
                <button class="header-btn" onclick="hideHistory()">✕</button>
            </h3>
            <div id="historyList"></div>
        </div>
    </div>

    <!-- Toast -->
    <div class="toast" id="toast"></div>

    <!-- Footer -->
    <div class="footer">
        <p>🦊 {{.AppName}}</p>
    </div>

    <script>
        // ==================== GAME STATE ====================
        const WORD_LENGTH = {{.WordLength}};
        const MAX_ATTEMPTS = {{.MaxAttempts}};
        const INITIAL_STATE = {{.InitialState}};
        const BASE_URL = "{{.BaseURL}}";
        const CSRF_TOKEN = "{{.CSRFToken}}";
        let isWOTD = {{.IsWOTD}};
        let currentUser = "{{.Username}}";
        let playerStats = {
            gamesPlayed: {{.Stats.GamesPlayed}},
            gamesWon: {{.Stats.GamesWon}}
        };

        function apiPath(path) {
            if (!path) {
                return BASE_URL === '/' ? '/' : BASE_URL + '/';
            }

            if (!path.startsWith('/')) {
                path = '/' + path;
            }

            return BASE_URL === '/' ? path : BASE_URL + path;
        }

        function jsonHeaders() {
            return {
                'Content-Type': 'application/json',
                'X-CSRF-Token': CSRF_TOKEN
            };
        }

        let grid = [];
        let currentRow = 0;
        let currentCol = 0;
        let currentGuess = '';
        let gameOver = false;
        let submitInFlight = false;
        let keyStates = {};

        // ==================== INITIALIZATION ====================
        function init() {
            buildGrid();
            buildKeyboard();
            restoreState();
            updateKeyboardDisplay();
        }

        function restoreState() {
            const guesses = INITIAL_STATE.guesses || [];
            const results = INITIAL_STATE.results || [];
            const completed = !!INITIAL_STATE.completed;
            const won = !!INITIAL_STATE.won;
            const attempts = Number(INITIAL_STATE.attempts || guesses.length || 0);

            keyStates = {};

            for (let r = 0; r < guesses.length; r++) {
                const guess = guesses[r] || '';
                const result = results[r] || [];

                for (let c = 0; c < Math.min(guess.length, WORD_LENGTH); c++) {
                    const tile = grid[r][c];
                    const ch = guess[c];
                    tile.textContent = ch;
                    tile.classList.remove('filled');

                    const state = result[c] === 2 ? 'correct' : result[c] === 1 ? 'present' : 'absent';
                    tile.classList.add(state);

                    const prev = keyStates[ch] || 0;
                    const rank = result[c] === 2 ? 3 : result[c] === 1 ? 2 : 1;
                    if (rank > prev) keyStates[ch] = rank;
                }
            }

            if (completed) {
                currentRow = Math.min(attempts, MAX_ATTEMPTS - 1);
                currentCol = 0;
                currentGuess = '';
                gameOver = true;
                setTimeout(() => showTrophy(won), 0);
            } else {
                currentRow = Math.min(attempts, MAX_ATTEMPTS - 1);
                currentCol = 0;
                currentGuess = '';
                gameOver = false;
            }
        }

        function buildGrid() {
            const gridEl = document.getElementById('grid');
            gridEl.innerHTML = '';
            grid = [];

            for (let r = 0; r < MAX_ATTEMPTS; r++) {
                const row = document.createElement('div');
                row.className = 'row';
                grid[r] = [];

                for (let c = 0; c < WORD_LENGTH; c++) {
                    const tile = document.createElement('div');
                    tile.className = 'tile';
                    tile.id = 'tile-' + r + '-' + c;
                    row.appendChild(tile);
                    grid[r][c] = tile;
                }
                gridEl.appendChild(row);
            }
        }

        function buildKeyboard() {
            const kb = document.getElementById('keyboard');
            kb.innerHTML = '';
            const rows = [
                ['q','w','e','r','t','y','u','i','o','p'],
                ['a','s','d','f','g','h','j','k','l'],
                ['Enter','z','x','c','v','b','n','m','⌫']
            ];

            rows.forEach(row => {
                const rowEl = document.createElement('div');
                rowEl.className = 'kb-row';

                row.forEach(key => {
                    const btn = document.createElement('button');
                    btn.type = 'button';
                    btn.className = 'key';
                    btn.textContent = key;
                    btn.dataset.key = key.toLowerCase();

                    if (key === 'Enter' || key === '⌫') {
                        btn.classList.add('wide');
                    }

                    btn.addEventListener('click', () => handleKey(key));
                    rowEl.appendChild(btn);
                });

                kb.appendChild(rowEl);
            });
        }

        // ==================== INPUT HANDLING ====================
        function isTextEntryActive() {
            const active = document.activeElement;
            if (!active) return false;

            return active.tagName === 'INPUT'
                || active.tagName === 'TEXTAREA'
                || active.isContentEditable;
        }

        function isLoginOpen() {
            return document.getElementById('loginModal').classList.contains('show');
        }

        document.addEventListener('keydown', (e) => {
            if (gameOver || isLoginOpen() || isTextEntryActive()) return;

            if (e.key === 'Enter') {
                e.preventDefault();
                handleKey('Enter');
            } else if (e.key === 'Backspace') {
                e.preventDefault();
                handleKey('⌫');
            } else if (/^[a-zA-Z]$/.test(e.key)) {
                handleKey(e.key.toLowerCase());
            }
        });

        function handleKey(key) {
            if (gameOver || isLoginOpen()) return;

            if (key === 'Enter') {
                submitGuess();
            } else if (key === '⌫' || key === 'backspace') {
                deleteLetter();
            } else if (currentCol < WORD_LENGTH) {
                addLetter(key);
            }
        }

        function addLetter(letter) {
            if (currentCol >= WORD_LENGTH) return;

            currentGuess += letter;
            const tile = grid[currentRow][currentCol];
            tile.textContent = letter;
            tile.classList.add('filled');
            currentCol++;
        }

        function deleteLetter() {
            if (currentCol <= 0) return;

            currentCol--;
            currentGuess = currentGuess.slice(0, -1);
            const tile = grid[currentRow][currentCol];
            tile.textContent = '';
            tile.classList.remove('filled');
        }

        async function submitGuess() {
            if (currentGuess.length !== WORD_LENGTH) {
                shakeRow();
                showToast('Not enough letters');
                return;
            }

            if (submitInFlight) {
                return;
            }

            const rowIndex = currentRow;
            const guess = currentGuess;

            // Lock input while dictionary validation runs.
            gameOver = true;
            submitInFlight = true;

            const guessResp = await submitGuessToServer(guess);
            if (!guessResp.ok) {
                showToast('Connection error');
                submitInFlight = false;
                gameOver = false;
                return;
            }

            if (!guessResp.valid) {
                shakeRow();
                showToast(guessResp.duplicate ? 'Word already guessed' : 'Not in word list');
                submitInFlight = false;
                gameOver = false;
                return;
            }

            submitInFlight = false;

            const result = guessResp.result;

            // Animate tiles
            for (let i = 0; i < WORD_LENGTH; i++) {
                const tile = grid[rowIndex][i];
                const delay = i * 300;

                setTimeout(() => {
                    tile.classList.add('flip');

                    setTimeout(() => {
                        tile.classList.remove('filled');
                        tile.classList.add(result[i] === 2 ? 'correct' : result[i] === 1 ? 'present' : 'absent');
                        tile.classList.remove('flip');

                        // Update key colors
                        const key = guess[i];
                        const keyEl = document.querySelector('.key[data-key="' + key + '"]');
                        if (keyEl) {
                            const currentRank = keyEl.classList.contains('correct') ? 3 :
                                                keyEl.classList.contains('present') ? 2 :
                                                keyEl.classList.contains('absent') ? 1 : 0;
                            const newRank = result[i] === 2 ? 3 : result[i] === 1 ? 2 : 1;

                            if (newRank >= currentRank) {
                                keyEl.classList.remove('correct', 'present', 'absent');
                                keyEl.classList.add(
                                    result[i] === 2 ? 'correct' :
                                    result[i] === 1 ? 'present' : 'absent'
                                );
                            }
                        }

                        // Last tile bounce
                        if (i === WORD_LENGTH - 1) {
                            tile.classList.add('bounce');
                            if (guessResp.won) {
                                winGame();
                            } else if (rowIndex >= MAX_ATTEMPTS - 1) {
                                loseGame();
                            } else {
                                nextRow();
                            }
                        }
                    }, 250);
                }, delay);
            }
        }

        function nextRow() {
            currentRow++;
            currentCol = 0;
            currentGuess = '';
            gameOver = false;
        }

        function shakeRow() {
            const row = grid[currentRow];
            row.forEach(tile => tile.classList.add('shake'));
            setTimeout(() => {
                row.forEach(tile => tile.classList.remove('shake'));
            }, 500);
        }

        // ==================== WIN/LOSE ====================
        function winGame() {
            showToast('🎉 Brilliant!');
            setTimeout(() => showTrophy(true), 1200);
            saveGame(currentGuess, true);
        }

        function loseGame() {
            showToast('😔 Better luck next round!');
            setTimeout(() => showTrophy(false), 1500);
            saveGame(currentGuess, false);
        }

        function renderTrophyStats() {
            document.getElementById('statPlayed').textContent = playerStats.gamesPlayed;
            document.getElementById('statWon').textContent = playerStats.gamesWon;
        }

        function showTrophy(won) {
            const overlay = document.getElementById('trophyOverlay');
            const endGameIcon = document.getElementById('endGameIcon');
            const endGameTitle = document.getElementById('endGameTitle');
            const stars = document.getElementById('trophyStars');
            overlay.classList.add('show');

            endGameIcon.textContent = won ? '🏆' : '🦊';
            endGameTitle.textContent = won ? 'Congratulations!' : 'Next time...';
            stars.style.display = won ? 'flex' : 'none';

            document.getElementById('trophySubtitle').textContent = won
                ? ('You guessed it in ' + (currentRow + 1) + ' ' + (currentRow === 0 ? 'try' : 'tries') + '!')
                : ('Round complete. Start a new challenge!');

            document.getElementById('confettiContainer').innerHTML = '';

            // Build trophy grid
            const trophyGrid = document.getElementById('trophyGrid');
            trophyGrid.innerHTML = '';

            for (let r = 0; r < MAX_ATTEMPTS; r++) {
                const row = document.createElement('div');
                row.className = 'trophy-row';

                for (let c = 0; c < WORD_LENGTH; c++) {
                    const tile = document.createElement('div');
                    tile.className = 'trophy-tile';
                    tile.textContent = grid[r][c].textContent || '';

                    if (grid[r][c].classList.contains('correct')) tile.classList.add('correct');
                    else if (grid[r][c].classList.contains('present')) tile.classList.add('present');
                    else if (grid[r][c].classList.contains('absent')) tile.classList.add('absent');

                    row.appendChild(tile);
                }
                trophyGrid.appendChild(row);
            }

            renderTrophyStats();

            // Confetti
            if (won) spawnConfetti();
        }

        async function closeTrophy() {
            document.getElementById('trophyOverlay').classList.remove('show');
            document.getElementById('confettiContainer').innerHTML = '';
            await startPracticeRound();
        }

        async function closeTrophyOnBackdrop(e) {
            if (e.target === document.getElementById('trophyOverlay')) {
                await closeTrophy();
            }
        }

        function resetBoard() {
            currentRow = 0;
            currentCol = 0;
            currentGuess = '';
            gameOver = false;
            keyStates = {};

            buildGrid();
            buildKeyboard();
            updateKeyboardDisplay();
        }

        async function startPracticeRound() {
            try {
                const resp = await fetch(apiPath('/api/practice-word'), {
                    method: 'POST',
                    headers: {'X-CSRF-Token': CSRF_TOKEN}
                });
                if (!resp.ok) {
                    showToast('Could not start practice round');
                    return;
                }

                const data = await resp.json();
                if (!data.ok) {
                    showToast('Could not start practice round');
                    return;
                }

                isWOTD = false;
                updateGameType();
                resetBoard();
                showToast('Practice round started');
            } catch (e) {
                showToast('Could not start practice round');
            }
        }

        async function submitGuessToServer(guess) {
            try {
                const resp = await fetch(apiPath('/api/guess'), {
                    method: 'POST',
                    headers: jsonHeaders(),
                    body: JSON.stringify({guess: guess})
                });

                if (!resp.ok) {
                    return {ok: false};
                }

                const data = await resp.json();
                return {
                    ok: true,
                    valid: !!data.valid,
                    duplicate: !!data.duplicate,
                    won: !!data.won,
                    result: data.result || []
                };
            } catch (e) {
                return {ok: false};
            }
        }

        function spawnConfetti() {
            const container = document.getElementById('confettiContainer');
            container.innerHTML = '';
            const colors = ['#E8751A', '#D44A1A', '#FFD700', '#538D4E', '#B59F3B', '#FF6B6B', '#4ECDC4'];

            for (let i = 0; i < 60; i++) {
                const confetti = document.createElement('div');
                confetti.className = 'confetti';
                confetti.style.left = Math.random() * 100 + '%';
                confetti.style.background = colors[Math.floor(Math.random() * colors.length)];
                confetti.style.width = (Math.random() * 8 + 6) + 'px';
                confetti.style.height = (Math.random() * 8 + 6) + 'px';
                confetti.style.borderRadius = Math.random() > 0.5 ? '50%' : '2px';
                confetti.style.animation = 'confettiFall ' + (Math.random() * 2 + 2) + 's linear ' + (Math.random() * 2) + 's forwards';
                container.appendChild(confetti);
            }
        }

        // ==================== KEYBOARD STATE ====================
        function updateKeyboardDisplay() {
            document.querySelectorAll('.key').forEach(key => {
                const letter = key.dataset.key;
                const rank = keyStates[letter] || 0;
                key.classList.remove('correct', 'present', 'absent');
                if (rank === 3) {
                    key.classList.add('correct');
                } else if (rank === 2) {
                    key.classList.add('present');
                } else if (rank === 1) {
                    key.classList.add('absent');
                }
            });
        }

        // ==================== TOAST ====================
        function showToast(msg) {
            const toast = document.getElementById('toast');
            toast.textContent = msg;
            toast.classList.add('show');
            setTimeout(() => toast.classList.remove('show'), 2500);
        }

        // ==================== LOGIN ====================
        function showLogin() {
            document.getElementById('loginModal').classList.add('show');
            document.getElementById('usernameInput').focus();
        }

        function closeLogin() {
            document.getElementById('loginModal').classList.remove('show');
        }

        function closeLoginOnBackdrop(e) {
            if (e.target === document.getElementById('loginModal')) {
                closeLogin();
            }
        }

        async function doLogin() {
            const username = document.getElementById('usernameInput').value.trim();
            const password = document.getElementById('passwordInput').value;
            if (!username || !password) {
                showToast('Please enter username and password to login/create');
                return;
            }

            try {
                const resp = await fetch(apiPath('/api/login'), {
                    method: 'POST',
                    headers: jsonHeaders(),
                    body: JSON.stringify({username, password})
                });
                const data = await resp.json();
                if (data.token) {
                    currentUser = data.username;
                    closeLogin();
                    showToast('Welcome, ' + data.username + '! 🦊');
                    updateGameType();
                } else {
                    showToast(data.error || 'Login/Create failed');
                }
            } catch (e) {
                showToast('Connection error');
            }
        }

        // ==================== HISTORY ====================
        async function showHistory() {
            const panel = document.getElementById('historyPanel');
            panel.classList.add('show');

            const list = document.getElementById('historyList');
            list.innerHTML = '<p style="text-align:center;color:var(--fox-subtle);padding:20px;">Loading...</p>';

            try {
                const resp = await fetch(apiPath('/api/history'));
                const data = await resp.json();

                if (data.error) {
                    list.innerHTML = '<p style="text-align:center;color:var(--fox-subtle);padding:20px;">' + data.error + '</p>';
                    return;
                }

                if (data.games.length === 0) {
                    list.innerHTML = '<p style="text-align:center;color:var(--fox-subtle);padding:20px;">No games yet. Start playing! 🎮</p>';
                    return;
                }

                list.innerHTML = data.games.map(g => {
                    const date = new Date(g.played_at).toLocaleDateString();
                    const resultClass = g.won ? 'win' : 'lose';
                    const resultText = g.won ? (g.attempts + ' tries') : 'Lost';

                    let guessesHTML = '';
                    if (g.guesses) {
                        g.guesses.forEach(guess => {
                            guessesHTML += '<div class="history-guess">';
                            guess.split('').forEach((letter) => {
                                const color = 'var(--fox-gray)';
                                guessesHTML += '<div class="history-tile" style="background:' + color + '">' + letter + '</div>';
                            });
                            guessesHTML += '</div>';
                        });
                    }

                    return '<div class="history-item">' +
                        '<div class="history-item-header">' +
                            '<span class="date">' + date + '</span>' +
                            '<span class="result ' + resultClass + '">' + resultText + '</span>' +
                        '</div>' +
                        '<div class="history-guesses">' + guessesHTML + '</div>' +
                    '</div>';
                }).join('');
            } catch (e) {
                list.innerHTML = '<p style="text-align:center;color:var(--fox-subtle);padding:20px;">Failed to load history</p>';
            }
        }

        function hideHistory() {
            document.getElementById('historyPanel').classList.remove('show');
        }

        function closeHistory(e) {
            if (e.target === document.getElementById('historyPanel')) {
                hideHistory();
            }
        }

        // ==================== GAME TYPE UPDATE ====================
        function updateGameType() {
            const badge = document.getElementById('gameTypeBadge');
            if (isWOTD) {
                badge.className = 'status-badge badge-wotd';
                document.getElementById('badgeIcon').textContent = '⭐';
                document.getElementById('badgeText').textContent = 'Word of the Day';
            } else {
                badge.className = 'status-badge badge-practice';
                document.getElementById('badgeIcon').textContent = '🎯';
                document.getElementById('badgeText').textContent = 'Practice Mode';
            }
        }

        // ==================== SAVE GAME ====================
        async function saveGame(guess, won) {
            if (!isWOTD) return;
            try {
                const resp = await fetch(apiPath('/api/save'), {
                    method: 'POST',
                    headers: jsonHeaders(),
                    body: JSON.stringify({
                        guess: guess,
                        won: won,
                        attempts: currentRow + 1
                    })
                });

                if (!resp.ok) {
                    return;
                }

                const data = await resp.json();
                if (typeof data.games_played === 'number' && typeof data.games_won === 'number') {
                    playerStats.gamesPlayed = data.games_played;
                    playerStats.gamesWon = data.games_won;

                    const trophyOpen = document.getElementById('trophyOverlay').classList.contains('show');
                    if (trophyOpen) {
                        renderTrophyStats();
                    }
                }
            } catch (e) {
                console.error('Failed to save game:', e);
            }
        }

        // ==================== ENTER KEY FOR LOGIN ====================
        document.getElementById('usernameInput').addEventListener('keydown', (e) => {
            if (e.key === 'Enter') {
                e.preventDefault();
                e.stopPropagation();
                doLogin();
            }
        });
        document.getElementById('passwordInput').addEventListener('keydown', (e) => {
            if (e.key === 'Enter') {
                e.preventDefault();
                e.stopPropagation();
                doLogin();
            }
        });

        // ==================== START ====================
        init();
    </script>
</body>
</html>`

// ==================== SERVER ====================

var appTemplate *template.Template
var appCfg *Config
var appDB *Database

func isTrustedProxyRequest(r *http.Request) bool {
	if r == nil {
		return false
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, parseErr := netip.ParseAddr(strings.TrimSpace(host))
	if parseErr != nil {
		return false
	}

	return addr.IsLoopback() || addr.IsPrivate()
}

func requestHost(r *http.Request) string {
	if r == nil {
		return ""
	}

	if isTrustedProxyRequest(r) {
		if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
			if idx := strings.Index(xfh, ","); idx >= 0 {
				xfh = strings.TrimSpace(xfh[:idx])
			}
			return xfh
		}
	}

	return strings.TrimSpace(r.Host)
}

func normalizeHostForCompare(raw string) string {
	h := strings.ToLower(strings.TrimSpace(raw))
	if h == "" {
		return ""
	}

	if host, port, err := net.SplitHostPort(h); err == nil {
		if (port == "80" || port == "443") && host != "" {
			return host
		}
		return net.JoinHostPort(host, port)
	}

	return h
}

func requestHostsForOriginCheck(r *http.Request) []string {
	if r == nil {
		return nil
	}

	seen := make(map[string]struct{})
	add := func(raw string, out []string) []string {
		h := normalizeHostForCompare(raw)
		if h == "" {
			return out
		}
		if _, ok := seen[h]; ok {
			return out
		}
		seen[h] = struct{}{}
		return append(out, h)
	}

	hosts := make([]string, 0, 4)
	hosts = add(requestHost(r), hosts)
	hosts = add(r.Host, hosts)
	if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
		if idx := strings.Index(xfh, ","); idx >= 0 {
			xfh = strings.TrimSpace(xfh[:idx])
		}
		hosts = add(xfh, hosts)
	}

	return hosts
}

func csrfTokenForSession(sessionID string) string {
	mac := hmac.New(sha256.New, []byte(appCfg.App.SecretKey))
	mac.Write([]byte("csrf:" + sessionID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func setCSRFCookie(w http.ResponseWriter, r *http.Request, sessionID string, maxAge int) {
	secure := isHTTPSRequest(r)
	csrfValue := csrfTokenForSession(sessionID)
	paths := []string{appCfg.App.BaseURL}
	if appCfg.App.BaseURL != "/" {
		paths = append(paths, "/")
	}

	for _, p := range paths {
		http.SetCookie(w, &http.Cookie{
			Name:     "foxle_csrf",
			Value:    csrfValue,
			Path:     p,
			MaxAge:   maxAge,
			HttpOnly: false,
			Secure:   secure,
			SameSite: http.SameSiteLaxMode,
		})
	}
}

func isSameOriginRequest(r *http.Request) bool {
	hosts := requestHostsForOriginCheck(r)
	if len(hosts) == 0 {
		authLogf("isSameOriginRequest false: no request hosts path=%s", func() string {
			if r == nil || r.URL == nil {
				return "<nil>"
			}
			return r.URL.Path
		}())
		return false
	}

	matches := func(raw string) bool {
		candidate := normalizeHostForCompare(raw)
		if candidate == "" {
			return false
		}
		for _, h := range hosts {
			if strings.EqualFold(candidate, h) {
				return true
			}
		}
		return false
	}

	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil {
			authLogf("isSameOriginRequest false: invalid origin=%s hosts=%v", redactHost(origin), hosts)
			return false
		}
		ok := matches(u.Host)
		authLogf("isSameOriginRequest origin host=%s hosts=%v result=%v", redactHost(u.Host), hosts, ok)
		return ok
	}

	referer := strings.TrimSpace(r.Header.Get("Referer"))
	if referer != "" {
		u, err := url.Parse(referer)
		if err != nil {
			authLogf("isSameOriginRequest false: invalid referer=%s hosts=%v", redactHost(referer), hosts)
			return false
		}
		ok := matches(u.Host)
		authLogf("isSameOriginRequest referer host=%s hosts=%v result=%v", redactHost(u.Host), hosts, ok)
		return ok
	}

	authLogf("isSameOriginRequest false: neither Origin nor Referer present hosts=%v", hosts)

	return false
}

func validateCSRF(r *http.Request, sessionID string) bool {
	if sessionID == "" {
		authLogf("validateCSRF false: empty sessionID")
		return false
	}
	if !isSameOriginRequest(r) {
		authLogf("validateCSRF false: same-origin check failed path=%s", r.URL.Path)
		return false
	}
	csrfHeader := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	expected := csrfTokenForSession(sessionID)
	if subtle.ConstantTimeCompare([]byte(csrfHeader), []byte(expected)) != 1 {
		authLogf("validateCSRF false: header mismatch path=%s sessionID=%s header=%s expected=%s", r.URL.Path, redactToken(sessionID), redactToken(csrfHeader), redactToken(expected))
		return false
	}
	matchesCookie := false
	csrfCookieCount := 0
	for _, c := range r.Cookies() {
		if c.Name != "foxle_csrf" {
			continue
		}
		csrfCookieCount++
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(c.Value)), []byte(expected)) == 1 {
			matchesCookie = true
			break
		}
	}
	if !matchesCookie {
		authLogf("validateCSRF false: no matching csrf cookie path=%s sessionID=%s csrfCookies=%d expected=%s", r.URL.Path, redactToken(sessionID), csrfCookieCount, redactToken(expected))
		return false
	}

	authLogf("validateCSRF ok path=%s sessionID=%s csrfCookies=%d", r.URL.Path, redactToken(sessionID), csrfCookieCount)

	return true
}

func cleanupExpiredData(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = appDB.Exec("DELETE FROM game_sessions WHERE expires_at < NOW()")
			_, _ = appDB.Exec("DELETE FROM user_sessions WHERE expires_at < NOW()")
		}
	}
}

func isHTTPSRequest(r *http.Request) bool {
	if r != nil && r.TLS != nil {
		return true
	}

	if r == nil {
		return false
	}

	if !isTrustedProxyRequest(r) {
		return false
	}

	proto := strings.TrimSpace(strings.ToLower(r.Header.Get("X-Forwarded-Proto")))
	if proto == "" {
		return false
	}
	if idx := strings.Index(proto, ","); idx >= 0 {
		proto = strings.TrimSpace(proto[:idx])
	}

	return proto == "https"
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	secure := isHTTPSRequest(r)
	paths := []string{appCfg.App.BaseURL}
	if appCfg.App.BaseURL != "/" {
		paths = append(paths, "/")
	}

	for _, p := range paths {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    value,
			Path:     p,
			MaxAge:   maxAge,
			HttpOnly: true,
			Secure:   secure,
			SameSite: http.SameSiteLaxMode,
		})
	}
}

func parseTemplate() error {
	tmpl, err := template.New("game").Parse(htmlTemplate)
	if err != nil {
		return fmt.Errorf("failed to parse template: %w", err)
	}
	appTemplate = tmpl
	return nil
}

func main() {
	// Load config
	cfg, err := loadConfig("config.ini")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}
	appCfg = cfg
	log.Printf("Starting %s on port %s...", cfg.App.Name, cfg.App.Port)

	// Load word list
	if err := loadWordList(); err != nil {
		log.Fatalf("Failed to load word list: %v", err)
	}
	log.Printf("Loaded %d words", len(validWords))

	// Init database
	db, err := NewDatabase(cfg)
	if err != nil {
		log.Fatalf("Failed to init database: %v", err)
	}

	if err := db.InitSchema("schema.sql"); err != nil {
		log.Fatalf("Failed to init schema: %v", err)
	}
	appDB = db
	defer appDB.Close()
	log.Println("Database initialized")

	// Parse template
	if err := parseTemplate(); err != nil {
		log.Fatalf("Failed to parse template: %v", err)
	}
	baseURL := normalizeBaseURL(cfg.App.BaseURL)
	mux := http.NewServeMux()

	// Serve static files
	staticPrefix := withBase(baseURL, "/static/")
	mux.Handle(staticPrefix, http.StripPrefix(staticPrefix, http.FileServer(http.Dir("static"))))
	if baseURL != "/" {
		// Compatibility route for proxies that strip base prefix before forwarding.
		mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.Dir("static"))))
	}

	// Routes
	homePath := withBase(baseURL, "/")
	if baseURL == "/" {
		mux.HandleFunc(homePath, serveHome)
	} else {
		mux.HandleFunc(baseURL, serveHome)
		mux.HandleFunc(homePath, serveHome)
		// Also serve root paths so deployments behind prefix-stripping proxies work.
		mux.HandleFunc("/", serveHome)
	}

	mux.HandleFunc(withBase(baseURL, "/api/login"), handleLogin)
	mux.HandleFunc(withBase(baseURL, "/api/save"), handleSave)
	mux.HandleFunc(withBase(baseURL, "/api/history"), handleHistory)
	mux.HandleFunc(withBase(baseURL, "/api/word"), handleWord)
	mux.HandleFunc(withBase(baseURL, "/api/validate"), handleValidate)
	mux.HandleFunc(withBase(baseURL, "/api/practice-word"), handlePracticeWord)
	mux.HandleFunc(withBase(baseURL, "/api/guess"), handleGuess)
	if baseURL != "/" {
		mux.HandleFunc("/api/login", handleLogin)
		mux.HandleFunc("/api/save", handleSave)
		mux.HandleFunc("/api/history", handleHistory)
		mux.HandleFunc("/api/word", handleWord)
		mux.HandleFunc("/api/validate", handleValidate)
		mux.HandleFunc("/api/practice-word", handlePracticeWord)
		mux.HandleFunc("/api/guess", handleGuess)
	}

	// Start server
	addr := ":" + cfg.App.Port
	if baseURL == "/" {
		log.Printf("🦊 %s is running at http://localhost%s", cfg.App.Name, addr)
	} else {
		log.Printf("🦊 %s is running at http://localhost%s%s/", cfg.App.Name, addr, baseURL)
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	cleanupCtx, cancelCleanup := context.WithCancel(context.Background())
	defer cancelCleanup()
	go cleanupExpiredData(cleanupCtx)

	shutdownDone := make(chan struct{})
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		cancelCleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			log.Printf("Graceful shutdown error: %v", err)
		}
		close(shutdownDone)
	}()

	err = server.ListenAndServe()
	if err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server failed: %v", err)
	}
	<-shutdownDone
}

// ==================== HTTP HANDLERS ====================

func serveHome(w http.ResponseWriter, r *http.Request) {
	cfg := appCfg
	db := appDB

	sessionInfo, sessionID, sessionToken := resolveSessionFromRequest(r)
	newGuestSession := false
	if sessionInfo == nil {
		token, err := createGuestSession()
		if err != nil {
			http.Error(w, "Failed to create session", http.StatusInternalServerError)
			return
		}
		sessionToken = token
		sessionInfo, sessionID = loadSessionByToken(sessionToken)
		if sessionInfo == nil {
			http.Error(w, "Failed to load session", http.StatusInternalServerError)
			return
		}
		newGuestSession = true
	}

	if sessionInfo != nil && sessionInfo.IsGuest {
		setSessionCookie(w, r, "foxle_session", sessionToken, 7*24*3600)
		setCSRFCookie(w, r, sessionID, 7*24*3600)
	} else {
		setSessionCookie(w, r, "foxle_session", sessionToken, 365*24*3600)
		setCSRFCookie(w, r, sessionID, 365*24*3600)
	}

	wotd, _ := db.GetWOTD()
	isWOTD := true
	if sessionInfo != nil && !sessionInfo.IsGuest {
		playedToday, err := db.HasPlayedWOTDToday(sessionInfo.UserID)
		if err == nil && playedToday {
			isWOTD = false
		}
	}

	gameToken := ""
	if !newGuestSession {
		gameToken = resolveGameTokenFromRequest(r, sessionID)
	}
	gameState := getGameSession(sessionID, gameToken)
	if gameState == nil {
		word := wotd
		mode := isWOTD
		if !mode {
			if rw, err := randomWord(); err == nil {
				word = rw
			}
		}
		gameToken, _ = createGameSession(sessionID, word, mode)
		gameState = getGameSession(sessionID, gameToken)
	}

	setSessionCookie(w, r, "foxle_game", gameToken, 7*24*3600)

	// Get stats
	var stats *UserStats
	var username string
	if sessionInfo != nil && !sessionInfo.IsGuest {
		stats, _ = db.GetStats(sessionInfo.UserID)
		username = sessionInfo.Username
	} else if sessionInfo != nil && sessionInfo.IsGuest {
		guestStats := guestStatsFromHistory(sessionInfo.GuestHistory)
		stats = &guestStats
	}
	if stats == nil {
		stats = &UserStats{}
	}

	initialState := map[string]interface{}{
		"attempts":  0,
		"guesses":   []string{},
		"results":   [][]int{},
		"completed": false,
		"won":       false,
	}
	if gameState != nil {
		initialState["attempts"] = gameState.Attempts
		initialState["guesses"] = gameState.Guesses
		initialState["results"] = gameState.Results
		initialState["completed"] = gameState.Completed
		initialState["won"] = gameState.Won
	}
	initialJSON, _ := json.Marshal(initialState)

	data := struct {
		AppName      string
		BaseURL      string
		CSRFToken    string
		WordLength   int
		MaxAttempts  int
		IsWOTD       bool
		InitialState template.JS
		Username     string
		Stats        UserStats
	}{
		AppName:      cfg.App.Name,
		BaseURL:      cfg.App.BaseURL,
		CSRFToken:    csrfTokenForSession(sessionID),
		WordLength:   cfg.Game.WordLength,
		MaxAttempts:  cfg.Game.MaxAttempts,
		IsWOTD:       gameState != nil && gameState.IsWOTD,
		InitialState: template.JS(initialJSON),
		Username:     username,
		Stats:        *stats,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := appTemplate.Execute(w, data); err != nil {
		http.Error(w, "Failed to render page", http.StatusInternalServerError)
		return
	}
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	_, currentSessionID, _ := resolveSessionFromRequest(r)
	if currentSessionID == "" || !validateCSRF(r, currentSessionID) {
		authLogf("handleLogin reject: csrf validation failed path=%s remote=%s origin=%s referer=%s host=%s", r.URL.Path, r.RemoteAddr, redactHost(r.Header.Get("Origin")), redactHost(r.Header.Get("Referer")), redactHost(r.Host))
		jsonResp(w, map[string]string{"error": "CSRF validation failed"}, http.StatusForbidden)
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResp(w, map[string]string{"error": "Invalid request"}, http.StatusBadRequest)
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || strings.TrimSpace(req.Password) == "" {
		jsonResp(w, map[string]string{"error": "Username and password required"}, http.StatusBadRequest)
		return
	}
	if len(req.Password) > 72 {
		jsonResp(w, map[string]string{"error": "Password too long"}, http.StatusBadRequest)
		return
	}

	db := appDB

	userID, err := db.AuthenticateOrCreateUser(req.Username, req.Password)
	if errors.Is(err, errInvalidCredentials) {
		jsonResp(w, map[string]string{"error": "Invalid username or password"}, http.StatusUnauthorized)
		return
	}
	if err != nil {
		jsonResp(w, map[string]string{"error": "Database error"}, http.StatusInternalServerError)
		return
	}

	token, err := createSession(userID, req.Username)
	if err != nil {
		jsonResp(w, map[string]string{"error": "Session error"}, http.StatusInternalServerError)
		return
	}

	setSessionCookie(w, r, "foxle_session", token, 365*24*3600)
	if sid, ok := parseAuthToken(token); ok {
		setCSRFCookie(w, r, sid, 365*24*3600)
	}

	jsonResp(w, map[string]string{
		"token":    token,
		"username": req.Username,
	}, http.StatusOK)
}

func handleSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	info, sessionID, _ := resolveSessionFromRequest(r)
	if info == nil {
		jsonResp(w, map[string]string{"error": "Unauthorized"}, http.StatusUnauthorized)
		return
	}
	if !validateCSRF(r, sessionID) {
		jsonResp(w, map[string]string{"error": "CSRF validation failed"}, http.StatusForbidden)
		return
	}

	var req struct {
		Guess    string `json:"guess"`
		Won      bool   `json:"won"`
		Attempts int    `json:"attempts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResp(w, map[string]string{"error": "Invalid request"}, http.StatusBadRequest)
		return
	}

	db := appDB

	gameToken := resolveGameTokenFromRequest(r, sessionID)
	gs := getGameSession(sessionID, gameToken)
	if gs == nil {
		jsonResp(w, map[string]string{"error": "Game session missing"}, http.StatusBadRequest)
		return
	}

	if info.IsGuest {
		history := append([]GuestHistoryEntry(nil), info.GuestHistory...)
		if !gs.Saved && gs.IsWOTD {
			entry := GuestHistoryEntry{
				Attempts: gs.Attempts,
				Won:      gs.Won,
				Guesses:  append([]string(nil), gs.Guesses...),
				PlayedAt: time.Now().Format(time.RFC3339),
			}
			history = append([]GuestHistoryEntry{entry}, history...)
			if len(history) > 50 {
				history = history[:50]
			}
			updateGuestHistory(sessionID, history)
			gs.Saved = true
			persistGameSession(sessionID, gameToken, gs)
		}

		stats := guestStatsFromHistory(history)

		jsonResp(w, map[string]interface{}{
			"status":       "saved",
			"games_played": stats.GamesPlayed,
			"games_won":    stats.GamesWon,
		}, http.StatusOK)
		return
	}

	if gs.Saved {
		stats, err := db.GetStats(info.UserID)
		if err != nil {
			jsonResp(w, map[string]string{"status": "saved"}, http.StatusOK)
			return
		}
		jsonResp(w, map[string]interface{}{
			"status":       "saved",
			"games_played": stats.GamesPlayed,
			"games_won":    stats.GamesWon,
		}, http.StatusOK)
		return
	}

	gameType := "practice"
	if gs.IsWOTD {
		gameType = "wotd"
	}

	err := db.RecordGame(info.UserID, gs.Word, gs.Attempts, gs.Won, gs.Guesses, gameType)
	if err != nil {
		log.Printf("Failed to save game: %v", err)
		jsonResp(w, map[string]string{"error": "Failed to save"}, http.StatusInternalServerError)
		return
	}

	gs.Saved = true
	persistGameSession(sessionID, gameToken, gs)

	stats, err := db.GetStats(info.UserID)
	if err != nil {
		jsonResp(w, map[string]string{"status": "saved"}, http.StatusOK)
		return
	}

	jsonResp(w, map[string]interface{}{
		"status":       "saved",
		"games_played": stats.GamesPlayed,
		"games_won":    stats.GamesWon,
	}, http.StatusOK)
}

func handleHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	info, _, _ := resolveSessionFromRequest(r)
	if info == nil {
		jsonResp(w, map[string]string{"error": "Please log in"}, http.StatusUnauthorized)
		return
	}

	if info.IsGuest {
		games := append([]GuestHistoryEntry(nil), info.GuestHistory...)
		jsonResp(w, map[string]interface{}{"games": games}, http.StatusOK)
		return
	}

	db := appDB

	games, err := db.GetHistory(info.UserID, 20)
	if err != nil {
		jsonResp(w, map[string]string{"error": "Failed to load history"}, http.StatusInternalServerError)
		return
	}

	type GameResp struct {
		Attempts int      `json:"attempts"`
		Won      bool     `json:"won"`
		Guesses  []string `json:"guesses"`
		PlayedAt string   `json:"played_at"`
	}

	resp := make([]GameResp, 0)
	for _, g := range games {
		resp = append(resp, GameResp{
			Attempts: g.Attempts,
			Won:      g.Won,
			Guesses:  g.Guesses,
			PlayedAt: g.Stats.LastPlayed,
		})
	}

	jsonResp(w, map[string]interface{}{"games": resp}, http.StatusOK)
}

func handleWord(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	jsonResp(w, map[string]string{"status": "disabled"}, http.StatusGone)
}

func handleValidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	word := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("word")))
	if word == "" {
		jsonResp(w, map[string]interface{}{"valid": false}, http.StatusOK)
		return
	}

	jsonResp(w, map[string]interface{}{"valid": isValidWord(word)}, http.StatusOK)
}

func handlePracticeWord(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	_, sessionID, _ := resolveSessionFromRequest(r)
	if sessionID == "" {
		jsonResp(w, map[string]string{"error": "Unauthorized"}, http.StatusUnauthorized)
		return
	}
	if !validateCSRF(r, sessionID) {
		jsonResp(w, map[string]string{"error": "CSRF validation failed"}, http.StatusForbidden)
		return
	}

	idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(validWords))))
	if err != nil {
		jsonResp(w, map[string]string{"error": "Failed to generate word"}, http.StatusInternalServerError)
		return
	}

	word := validWords[idx.Int64()]
	gameToken := resolveGameTokenFromRequest(r, sessionID)
	if gameToken == "" {
		gameToken, _ = createGameSession(sessionID, word, false)
		setSessionCookie(w, r, "foxle_game", gameToken, 7*24*3600)
	} else {
		setGameSession(sessionID, gameToken, word, false)
	}

	jsonResp(w, map[string]interface{}{"ok": true, "wotd": false}, http.StatusOK)
}

func handleGuess(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Guess string `json:"guess"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResp(w, map[string]string{"error": "Invalid request"}, http.StatusBadRequest)
		return
	}

	guess := strings.TrimSpace(strings.ToLower(req.Guess))
	if guess == "" || !isValidWord(guess) {
		jsonResp(w, map[string]interface{}{"valid": false}, http.StatusOK)
		return
	}

	_, sessionID, _ := resolveSessionFromRequest(r)
	if sessionID == "" {
		authLogf("handleGuess reject: unauthorized path=%s remote=%s origin=%s referer=%s host=%s", r.URL.Path, r.RemoteAddr, redactHost(r.Header.Get("Origin")), redactHost(r.Header.Get("Referer")), redactHost(r.Host))
		jsonResp(w, map[string]string{"error": "Unauthorized"}, http.StatusUnauthorized)
		return
	}
	if !validateCSRF(r, sessionID) {
		authLogf("handleGuess reject: csrf validation failed path=%s sessionID=%s", r.URL.Path, redactToken(sessionID))
		jsonResp(w, map[string]string{"error": "CSRF validation failed"}, http.StatusForbidden)
		return
	}

	gameToken := resolveGameTokenFromRequest(r, sessionID)
	gs := getGameSession(sessionID, gameToken)
	if gs == nil {
		jsonResp(w, map[string]string{"error": "Game session missing"}, http.StatusBadRequest)
		return
	}
	if gs.Completed {
		jsonResp(w, map[string]interface{}{"valid": false, "completed": true}, http.StatusOK)
		return
	}
	for _, priorGuess := range gs.Guesses {
		if strings.EqualFold(priorGuess, guess) {
			jsonResp(w, map[string]interface{}{"valid": false, "duplicate": true}, http.StatusOK)
			return
		}
	}

	gs.Attempts++
	attempts := gs.Attempts
	word := gs.Word
	gs.Guesses = append(gs.Guesses, guess)

	result := evaluateGuessGo(guess, word)
	won := strings.EqualFold(guess, word)

	maxAttempts := appCfg.Game.MaxAttempts
	shouldReveal := won || attempts >= maxAttempts

	gs.Results = append(gs.Results, result)
	gs.Completed = shouldReveal
	gs.Won = won
	if shouldReveal {
		gs.Saved = false
	}
	persistGameSession(sessionID, gameToken, gs)

	resp := map[string]interface{}{
		"valid":     true,
		"won":       won,
		"result":    result,
		"completed": shouldReveal,
	}

	jsonResp(w, resp, http.StatusOK)
}

func jsonResp(w http.ResponseWriter, data interface{}, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("Failed to encode JSON response: %v", err)
	}
}

// ==================== EVALUATE GUESS (JS equivalent in Go for reference) ====================
func evaluateGuessGo(guess, word string) []int {
	result := make([]int, len(guess))
	wordRunes := []rune(word)
	guessRunes := []rune(guess)

	for i := range guessRunes {
		if guessRunes[i] == wordRunes[i] {
			result[i] = 2
			wordRunes[i] = -1
			guessRunes[i] = -1
		}
	}

	for i := range guessRunes {
		if guessRunes[i] == -1 {
			continue
		}
		for j := range wordRunes {
			if wordRunes[j] == guessRunes[i] {
				result[i] = 1
				wordRunes[j] = -1
				break
			}
		}
	}

	return result
}
