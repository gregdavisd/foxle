package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
	"gopkg.in/ini.v1"
)

// ==================== CONFIG ====================

type Config struct {
	App struct {
		Name      string
		Port      string
		SecretKey string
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

	return cfg, nil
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

func (d *Database) GetOrCreateUser(username string) (int, error) {
	var id int
	err := d.QueryRow("SELECT id FROM users WHERE username = $1", username).Scan(&id)
	if err == sql.ErrNoRows {
		hash, err := hashPassword(username)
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
		// Create default stats
		_, err = d.Exec(
			"INSERT INTO user_stats (user_id) VALUES ($1) ON CONFLICT DO NOTHING",
			id,
		)
		return id, err
	}
	return id, err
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

	guessesJSON, _ := json.Marshal(guesses)
	_, err := d.Exec(
		`INSERT INTO games (user_id, word, attempts, won, guesses, game_type) 
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		userID, word, attempts, won, guessesJSON, gameType,
	)
	if err != nil {
		return err
	}

	if gameType == "wotd" {
		_, err = d.Exec(
			`UPDATE user_stats SET 
				games_played = games_played + 1,
				games_won = games_won + CASE WHEN $4 THEN 1 ELSE 0 END,
				current_streak = CASE WHEN $4 THEN current_streak + 1 ELSE 0 END,
				max_streak = GREATEST(max_streak, CASE WHEN $4 THEN current_streak + 1 ELSE 0 END),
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
		var guessesJSON []byte
		err := rows.Scan(&g.Word, &g.Attempts, &g.Won, &guessesJSON, &g.Stats.LastPlayed, &g.IsWOTD)
		if err != nil {
			continue
		}
		json.Unmarshal(guessesJSON, &g.Guesses)
		g.IsWOTD = false // simplified
		results = append(results, g)
	}
	return results, rows.Err()
}

// ==================== SESSION MANAGEMENT ====================

var sessionStore = struct {
	sync.RWMutex
	sessions map[string]*SessionInfo
}{sessions: make(map[string]*SessionInfo)}

var gameStore = struct {
	sync.RWMutex
	sessions map[string]*GameSession
}{sessions: make(map[string]*GameSession)}

func createSession(userID int, username string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)

	sessionStore.Lock()
	sessionStore.sessions[token] = &SessionInfo{UserID: userID, Username: username, IsGuest: false}
	sessionStore.Unlock()

	return token, nil
}

func createGuestSession() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)

	sessionStore.Lock()
	sessionStore.sessions[token] = &SessionInfo{
		IsGuest:   true,
		ExpiresAt: time.Now().Add(7 * 24 * time.Hour),
	}
	sessionStore.Unlock()

	return token, nil
}

func validateSession(token string) *SessionInfo {
	sessionStore.RLock()
	info := sessionStore.sessions[token]
	sessionStore.RUnlock()

	if info == nil {
		return nil
	}

	if info.IsGuest && !info.ExpiresAt.IsZero() && time.Now().After(info.ExpiresAt) {
		deleteSession(token)
		return nil
	}

	return info
}

func deleteSession(token string) {
	sessionStore.Lock()
	delete(sessionStore.sessions, token)
	sessionStore.Unlock()
}

func createGameSession(word string, isWOTD bool) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)

	gameStore.Lock()
	gameStore.sessions[token] = &GameSession{Word: word, IsWOTD: isWOTD, Attempts: 0, Guesses: []string{}, Results: [][]int{}}
	gameStore.Unlock()

	return token, nil
}

func getGameSession(token string) *GameSession {
	gameStore.RLock()
	defer gameStore.RUnlock()
	return gameStore.sessions[token]
}

func setGameSession(token, word string, isWOTD bool) {
	gameStore.Lock()
	gameStore.sessions[token] = &GameSession{Word: word, IsWOTD: isWOTD, Attempts: 0, Guesses: []string{}, Results: [][]int{}}
	gameStore.Unlock()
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
	hash := sha256.Sum256([]byte(password))
	return hex.EncodeToString(hash[:]), nil
}

func verifyPassword(password, hash string) bool {
	hashed, err := hashPassword(password)
	if err != nil {
		return false
	}
	return hashed == hash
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
    <title>{{.AppName}} - Wordle Clone</title>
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
            height: var(--key-size);
            min-width: calc(var(--key-size) * 0.85);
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
            min-width: calc(var(--key-size) * 1.6);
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

        .trophy-answers {
            margin-top: 12px;
            padding: 12px;
            background: rgba(0, 0, 0, 0.2);
            border-radius: 10px;
            text-align: left;
        }

        .trophy-answers h4 {
            font-size: 12px;
            color: var(--fox-subtle);
            margin-bottom: 8px;
            text-transform: uppercase;
            letter-spacing: 1px;
        }

        .trophy-answer {
            display: flex;
            justify-content: space-between;
            align-items: center;
            padding: 4px 0;
            font-size: 14px;
            color: var(--fox-subtle);
        }

        .trophy-answer .word {
            font-weight: 700;
            color: var(--fox-text);
        }

        .trophy-answer .count {
            background: var(--fox-input);
            padding: 2px 10px;
            border-radius: 12px;
            font-size: 12px;
            font-weight: 600;
        }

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
        }

        @media (max-height: 600px) {
            .tile {
                --tile-size: min(50px, calc((100vw - 40px) / 7));
            }
            .key {
                --key-size: min(42px, calc((100vw - 40px) / 29));
            }
        }

        /* Scrollbar */
        ::-webkit-scrollbar { width: 6px; }
        ::-webkit-scrollbar-track { background: transparent; }
        ::-webkit-scrollbar-thumb { background: var(--fox-border); border-radius: 3px; }
    </style>
</head>
<body>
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
    <div class="trophy-overlay" id="trophyOverlay">
        <div class="trophy-card">
            <span class="trophy-decoration">🦊</span>
            <span class="trophy-decoration">🌟</span>
            <span class="trophy-decoration">🎉</span>
            <span class="trophy-decoration">✨</span>
            <div class="trophy-content">
                <div class="trophy-icon">🏆</div>
                <div class="trophy-title">Congratulations!</div>
                <div class="trophy-subtitle" id="trophySubtitle">You guessed the word!</div>
                <div class="trophy-stars">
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
                    <div class="trophy-stat">
                        <div class="trophy-stat-value" id="statStreak">0</div>
                        <div class="trophy-stat-label">Streak</div>
                    </div>
                    <div class="trophy-stat">
                        <div class="trophy-stat-value" id="statMaxStreak">0</div>
                        <div class="trophy-stat-label">Max</div>
                    </div>
                </div>
                <div class="trophy-grid" id="trophyGrid"></div>
                <div class="trophy-answers" id="trophyAnswers"></div>
                <button class="trophy-close" onclick="closeTrophy()">Continue Playing 🎮</button>
            </div>
        </div>
    </div>

    <!-- Confetti -->
    <div class="confetti-container" id="confettiContainer"></div>

    <!-- Login Modal -->
    <div class="modal-overlay" id="loginModal">
        <div class="modal">
            <h3>🦊 Welcome to {{.AppName}}</h3>
            <input type="text" id="usernameInput" placeholder="Enter username..." maxlength="30" autofocus>
            <button class="modal-btn" onclick="doLogin()">Play as Guest</button>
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
        <p>🦊 {{.AppName}} — A Wordle Clone</p>
    </div>

    <script>
        // ==================== GAME STATE ====================
        const WORD_LENGTH = {{.WordLength}};
        const MAX_ATTEMPTS = {{.MaxAttempts}};
        const INITIAL_STATE = {{.InitialState}};
        let revealedWord = '';
        let isWOTD = {{.IsWOTD}};
        let sessionToken = "{{.SessionToken}}";
        let currentUser = "{{.Username}}";

        let grid = [];
        let currentRow = 0;
        let currentCol = 0;
        let currentGuess = '';
        let gameOver = false;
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
                if (!won && INITIAL_STATE.word) revealedWord = INITIAL_STATE.word;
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
        document.addEventListener('keydown', (e) => {
            if (gameOver) return;

            if (e.key === 'Enter') {
                handleKey('Enter');
            } else if (e.key === 'Backspace') {
                handleKey('⌫');
            } else if (/^[a-zA-Z]$/.test(e.key)) {
                handleKey(e.key.toLowerCase());
            }
        });

        function handleKey(key) {
            if (gameOver) return;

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

            const rowIndex = currentRow;
            const guess = currentGuess;

            // Lock input while dictionary validation runs.
            gameOver = true;

            const guessResp = await submitGuessToServer(guess);
            if (!guessResp.ok) {
                showToast('Connection error');
                gameOver = false;
                return;
            }

            if (!guessResp.valid) {
                shakeRow();
                showToast('Not in word list');
                gameOver = false;
                return;
            }

            const result = guessResp.result;
            revealedWord = guessResp.word || '';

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
            const reveal = revealedWord ? revealedWord.toUpperCase() : 'UNKNOWN';
            showToast('😔 The word was "' + reveal + '"');
            setTimeout(() => showTrophy(false), 1500);
            saveGame(currentGuess, false);
        }

        function showTrophy(won) {
            const overlay = document.getElementById('trophyOverlay');
            overlay.classList.add('show');

            document.getElementById('trophySubtitle').textContent = won
                ? ('You guessed it in ' + (currentRow + 1) + ' ' + (currentRow === 0 ? 'try' : 'tries') + '!')
                : ('The word was "' + (revealedWord ? revealedWord.toUpperCase() : 'UNKNOWN') + '"');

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

            // Stats
            document.getElementById('statPlayed').textContent = {{.Stats.GamesPlayed}};
            document.getElementById('statWon').textContent = {{.Stats.GamesWon}};
            document.getElementById('statStreak').textContent = {{.Stats.CurrentStreak}};
            document.getElementById('statMaxStreak').textContent = {{.Stats.MaxStreak}};

            // Answers
            const answers = document.getElementById('trophyAnswers');
            answers.innerHTML = '<h4>Previous Answers</h4>';

            // Confetti
            if (won) spawnConfetti();
        }

        async function closeTrophy() {
            document.getElementById('trophyOverlay').classList.remove('show');
            document.getElementById('confettiContainer').innerHTML = '';
            await startPracticeRound();
        }

        function resetBoard() {
            currentRow = 0;
            currentCol = 0;
            currentGuess = '';
            gameOver = false;
            revealedWord = '';
            keyStates = {};

            buildGrid();
            buildKeyboard();
            updateKeyboardDisplay();
        }

        async function startPracticeRound() {
            try {
                const resp = await fetch('/api/practice-word');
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
                const resp = await fetch('/api/guess', {
                    method: 'POST',
                    headers: {'Content-Type': 'application/json'},
                    body: JSON.stringify({guess: guess})
                });

                if (!resp.ok) {
                    return {ok: false};
                }

                const data = await resp.json();
                return {
                    ok: true,
                    valid: !!data.valid,
                    won: !!data.won,
                    result: data.result || [],
                    word: data.word || ''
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

        async function doLogin() {
            const username = document.getElementById('usernameInput').value.trim();
            if (!username) {
                showToast('Please enter a username');
                return;
            }

            try {
                const resp = await fetch('/api/login', {
                    method: 'POST',
                    headers: {'Content-Type': 'application/json'},
                    body: JSON.stringify({username})
                });
                const data = await resp.json();
                if (data.token) {
                    sessionToken = data.token;
                    currentUser = data.username;
                    closeLogin();
                    showToast('Welcome, ' + data.username + '! 🦊');
                    updateGameType();
                } else {
                    showToast(data.error || 'Login failed');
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
                const resp = await fetch('/api/history');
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
                            const result = evaluateGuess(guess, g.word);
                            guessesHTML += '<div class="history-guess">';
                            guess.split('').forEach((letter, i) => {
                                const color = result[i] === 2 ? 'var(--fox-green)' :
                                              result[i] === 1 ? 'var(--fox-yellow)' : 'var(--fox-gray)';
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

        function evaluateGuess(guess, word) {
            const result = new Array(guess.length).fill(0);
            const wordChars = word.split('');
            const guessChars = guess.split('');

            for (let i = 0; i < guessChars.length; i++) {
                if (guessChars[i] === wordChars[i]) {
                    result[i] = 2;
                    wordChars[i] = null;
                    guessChars[i] = null;
                }
            }

            for (let i = 0; i < guessChars.length; i++) {
                if (guessChars[i] === null) {
                    continue;
                }
                const idx = wordChars.indexOf(guessChars[i]);
                if (idx !== -1) {
                    result[i] = 1;
                    wordChars[idx] = null;
                }
            }

            return result;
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
            if (!sessionToken) return;
            if (!isWOTD) return;
            try {
                await fetch('/api/save', {
                    method: 'POST',
                    headers: {
                        'Content-Type': 'application/json',
                        'X-Session-Token': sessionToken
                    },
                    body: JSON.stringify({
                        guess: guess,
                        won: won,
                        attempts: currentRow + 1
                    })
                });
            } catch (e) {
                console.error('Failed to save game:', e);
            }
        }

        // ==================== ENTER KEY FOR LOGIN ====================
        document.getElementById('usernameInput').addEventListener('keydown', (e) => {
            if (e.key === 'Enter') doLogin();
        });

        // ==================== START ====================
        init();
    </script>
</body>
</html>`

// ==================== SERVER ====================

var appTemplate *template.Template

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
	defer db.Close()

	if err := db.InitSchema("schema.sql"); err != nil {
		log.Fatalf("Failed to init schema: %v", err)
	}
	log.Println("Database initialized")

	// Parse template
	if err := parseTemplate(); err != nil {
		log.Fatalf("Failed to parse template: %v", err)
	}

	// Serve static files
	http.Handle("/static/", http.FileServer(http.Dir("static")))

	// Routes
	http.HandleFunc("/", serveHome)
	http.HandleFunc("/api/login", handleLogin)
	http.HandleFunc("/api/save", handleSave)
	http.HandleFunc("/api/history", handleHistory)
	http.HandleFunc("/api/word", handleWord)
	http.HandleFunc("/api/validate", handleValidate)
	http.HandleFunc("/api/practice-word", handlePracticeWord)
	http.HandleFunc("/api/guess", handleGuess)

	// Start server
	addr := ":" + cfg.App.Port
	log.Printf("🦊 %s is running at http://localhost%s", cfg.App.Name, addr)
	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

// ==================== HTTP HANDLERS ====================

func serveHome(w http.ResponseWriter, r *http.Request) {
	cfg, _ := loadConfig("config.ini")
	db, _ := NewDatabase(cfg)
	defer db.Close()

	sessionToken := ""
	if cookie, err := r.Cookie("foxle_session"); err == nil {
		sessionToken = cookie.Value
	}
	newGuestSession := false
	sessionInfo := validateSession(sessionToken)
	if sessionInfo == nil {
		sessionToken, _ = createGuestSession()
		sessionInfo = validateSession(sessionToken)
		newGuestSession = true
	}

	if sessionInfo != nil && sessionInfo.IsGuest {
		http.SetCookie(w, &http.Cookie{
			Name:     "foxle_session",
			Value:    sessionToken,
			Path:     "/",
			MaxAge:   7 * 24 * 3600,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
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
		if cookie, err := r.Cookie("foxle_game"); err == nil {
			gameToken = cookie.Value
		}
	}
	gameState := getGameSession(gameToken)
	if gameState == nil {
		word := wotd
		mode := isWOTD
		if !mode {
			if rw, err := randomWord(); err == nil {
				word = rw
			}
		}
		gameToken, _ = createGameSession(word, mode)
		gameState = getGameSession(gameToken)
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "foxle_game",
		Value:    gameToken,
		Path:     "/",
		MaxAge:   7 * 24 * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	// Get stats
	var stats *UserStats
	var username string
	if sessionInfo != nil && !sessionInfo.IsGuest {
		stats, _ = db.GetStats(sessionInfo.UserID)
		username = sessionInfo.Username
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
		"word":      "",
	}
	if gameState != nil {
		initialState["attempts"] = gameState.Attempts
		initialState["guesses"] = gameState.Guesses
		initialState["results"] = gameState.Results
		initialState["completed"] = gameState.Completed
		initialState["won"] = gameState.Won
		if gameState.Completed {
			initialState["word"] = gameState.Word
		}
	}
	initialJSON, _ := json.Marshal(initialState)

	data := struct {
		AppName      string
		WordLength   int
		MaxAttempts  int
		IsWOTD       bool
		InitialState template.JS
		SessionToken string
		Username     string
		Stats        UserStats
	}{
		AppName:      cfg.App.Name,
		WordLength:   cfg.Game.WordLength,
		MaxAttempts:  cfg.Game.MaxAttempts,
		IsWOTD:       gameState != nil && gameState.IsWOTD,
		InitialState: template.JS(initialJSON),
		SessionToken: sessionToken,
		Username:     username,
		Stats:        *stats,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	appTemplate.Execute(w, data)
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Username string `json:"username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResp(w, map[string]string{"error": "Invalid request"}, http.StatusBadRequest)
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		jsonResp(w, map[string]string{"error": "Username required"}, http.StatusBadRequest)
		return
	}

	cfg, _ := loadConfig("config.ini")
	db, _ := NewDatabase(cfg)
	defer db.Close()

	userID, err := db.GetOrCreateUser(req.Username)
	if err != nil {
		jsonResp(w, map[string]string{"error": "Database error"}, http.StatusInternalServerError)
		return
	}

	token, err := createSession(userID, req.Username)
	if err != nil {
		jsonResp(w, map[string]string{"error": "Session error"}, http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "foxle_session",
		Value:    token,
		Path:     "/",
		MaxAge:   365 * 24 * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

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

	token := r.Header.Get("X-Session-Token")
	if cookie, err := r.Cookie("foxle_session"); err == nil {
		token = cookie.Value
	}

	info := validateSession(token)
	if info == nil {
		jsonResp(w, map[string]string{"error": "Unauthorized"}, http.StatusUnauthorized)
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

	cfg, _ := loadConfig("config.ini")
	db, _ := NewDatabase(cfg)
	defer db.Close()

	gameToken := ""
	if cookie, err := r.Cookie("foxle_game"); err == nil {
		gameToken = cookie.Value
	}
	gs := getGameSession(gameToken)
	if gs == nil {
		jsonResp(w, map[string]string{"error": "Game session missing"}, http.StatusBadRequest)
		return
	}
	if gs.Saved {
		jsonResp(w, map[string]string{"status": "saved"}, http.StatusOK)
		return
	}

	if info.IsGuest {
		if gs.IsWOTD {
			sessionStore.Lock()
			current := sessionStore.sessions[token]
			if current != nil {
				entry := GuestHistoryEntry{
					Word:     gs.Word,
					Attempts: req.Attempts,
					Won:      req.Won,
					Guesses:  append([]string(nil), gs.Guesses...),
					PlayedAt: time.Now().Format(time.RFC3339),
				}
				current.GuestHistory = append([]GuestHistoryEntry{entry}, current.GuestHistory...)
				if len(current.GuestHistory) > 50 {
					current.GuestHistory = current.GuestHistory[:50]
				}
			}
			sessionStore.Unlock()

			gameStore.Lock()
			if gameStore.sessions[gameToken] != nil {
				gameStore.sessions[gameToken].Saved = true
			}
			gameStore.Unlock()
		}

		jsonResp(w, map[string]string{"status": "saved"}, http.StatusOK)
		return
	}

	gameType := "practice"
	if gs.IsWOTD {
		gameType = "wotd"
	}

	err := db.RecordGame(info.UserID, gs.Word, req.Attempts, req.Won, []string{req.Guess}, gameType)
	if err != nil {
		log.Printf("Failed to save game: %v", err)
		jsonResp(w, map[string]string{"error": "Failed to save"}, http.StatusInternalServerError)
		return
	}

	gameStore.Lock()
	if gameStore.sessions[gameToken] != nil {
		gameStore.sessions[gameToken].Saved = true
	}
	gameStore.Unlock()

	jsonResp(w, map[string]string{"status": "saved"}, http.StatusOK)
}

func handleHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token := r.Header.Get("X-Session-Token")
	if cookie, err := r.Cookie("foxle_session"); err == nil {
		token = cookie.Value
	}

	info := validateSession(token)
	if info == nil {
		jsonResp(w, map[string]string{"error": "Please log in"}, http.StatusUnauthorized)
		return
	}

	if info.IsGuest {
		games := make([]GuestHistoryEntry, 0)
		sessionStore.RLock()
		if current := sessionStore.sessions[token]; current != nil {
			games = append(games, current.GuestHistory...)
		}
		sessionStore.RUnlock()
		jsonResp(w, map[string]interface{}{"games": games}, http.StatusOK)
		return
	}

	cfg, _ := loadConfig("config.ini")
	db, _ := NewDatabase(cfg)
	defer db.Close()

	games, err := db.GetHistory(info.UserID, 20)
	if err != nil {
		jsonResp(w, map[string]string{"error": "Failed to load history"}, http.StatusInternalServerError)
		return
	}

	type GameResp struct {
		Word     string   `json:"word"`
		Attempts int      `json:"attempts"`
		Won      bool     `json:"won"`
		Guesses  []string `json:"guesses"`
		PlayedAt string   `json:"played_at"`
	}

	resp := make([]GameResp, 0)
	for _, g := range games {
		resp = append(resp, GameResp{
			Word:     g.Word,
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
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(validWords))))
	if err != nil {
		jsonResp(w, map[string]string{"error": "Failed to generate word"}, http.StatusInternalServerError)
		return
	}

	word := validWords[idx.Int64()]
	gameToken := ""
	if cookie, err := r.Cookie("foxle_game"); err == nil {
		gameToken = cookie.Value
	}
	if gameToken == "" {
		gameToken, _ = createGameSession(word, false)
		http.SetCookie(w, &http.Cookie{
			Name:     "foxle_game",
			Value:    gameToken,
			Path:     "/",
			MaxAge:   7 * 24 * 3600,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
	} else {
		setGameSession(gameToken, word, false)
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

	gameToken := ""
	if cookie, err := r.Cookie("foxle_game"); err == nil {
		gameToken = cookie.Value
	}
	gs := getGameSession(gameToken)
	if gs == nil {
		jsonResp(w, map[string]string{"error": "Game session missing"}, http.StatusBadRequest)
		return
	}

	gameStore.Lock()
	active := gameStore.sessions[gameToken]
	if active == nil {
		gameStore.Unlock()
		jsonResp(w, map[string]string{"error": "Game session missing"}, http.StatusBadRequest)
		return
	}
	if active.Completed {
		gameStore.Unlock()
		jsonResp(w, map[string]interface{}{"valid": false, "completed": true}, http.StatusOK)
		return
	}
	active.Attempts++
	attempts := active.Attempts
	word := active.Word
	active.Guesses = append(active.Guesses, guess)
	gameStore.Unlock()

	result := evaluateGuessGo(guess, word)
	won := strings.EqualFold(guess, word)

	maxAttempts := 6
	if cfg, err := loadConfig("config.ini"); err == nil && cfg.Game.MaxAttempts > 0 {
		maxAttempts = cfg.Game.MaxAttempts
	}
	shouldReveal := won || attempts >= maxAttempts

	gameStore.Lock()
	if gameStore.sessions[gameToken] != nil {
		gameStore.sessions[gameToken].Results = append(gameStore.sessions[gameToken].Results, result)
		gameStore.sessions[gameToken].Completed = shouldReveal
		gameStore.sessions[gameToken].Won = won
		if shouldReveal {
			gameStore.sessions[gameToken].Saved = false
		}
	}
	gameStore.Unlock()

	resp := map[string]interface{}{
		"valid":     true,
		"won":       won,
		"result":    result,
		"completed": shouldReveal,
	}
	if shouldReveal {
		resp["word"] = word
	}

	jsonResp(w, resp, http.StatusOK)
}

func jsonResp(w http.ResponseWriter, data interface{}, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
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
