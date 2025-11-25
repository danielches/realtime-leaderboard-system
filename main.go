package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/go-redis/redis/v8"
)

type contextKey string

const userContextKey = contextKey("userID")

var ctx = context.Background()
var rdb *redis.Client

type User struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type ScoreSubmission struct {
	UserID string  `json:"user_id"`
	Score  float64 `json:"score"`
	Game   string  `json:"game"`
}

func main() {
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		panic("REDIS_ADDR environment variable not set")
	}
	rdb = redis.NewClient(&redis.Options{
		Addr: redisAddr,
	})

	_, err := rdb.Ping(ctx).Result()
	if err != nil {
		log.Fatalf("Не удалось подключиться к Redis по адресу %s: %v", redisAddr, err)
	}
	fmt.Printf("Успешно подключились к Redis по адресу %s!\n", redisAddr)

	fs := http.FileServer(http.Dir("./static"))
	http.Handle("/", fs)

	http.HandleFunc("/register", registerUser)
	http.HandleFunc("/login", loginUser)
	http.HandleFunc("/leaderboard", getLeaderboard)

	http.Handle("/submit-score", authMiddleware(http.HandlerFunc(submitScore)))
	http.Handle("/my-rank", authMiddleware(http.HandlerFunc(getUserRank)))
	http.Handle("/check-session", authMiddleware(http.HandlerFunc(checkSession)))
	http.Handle("/logout", authMiddleware(http.HandlerFunc(logoutUser)))

	fmt.Println("Сервер запущен на http://localhost:8080")
	log.Fatal(http.ListenAndServe(":8080", nil))
}

func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("session_token")
		if err != nil {
			if errors.Is(err, http.ErrNoCookie) {
				http.Error(w, "Требуется авторизация", http.StatusUnauthorized)
				return
			}
			http.Error(w, "Ошибка сервера", http.StatusBadRequest)
			return
		}

		sessionToken := cookie.Value
		userID, err := rdb.Get(ctx, "session:"+sessionToken).Result()
		if err != nil {
			http.Error(w, "Неверная сессия", http.StatusUnauthorized)
			return
		}

		ctxWithUser := context.WithValue(r.Context(), userContextKey, userID)
		r = r.WithContext(ctxWithUser)

		next.ServeHTTP(w, r)
	})
}

func loginUser(w http.ResponseWriter, r *http.Request) {
	var user User
	json.NewDecoder(r.Body).Decode(&user)
	storedHash, err := rdb.HGet(ctx, "user:"+user.Username, "password").Result()
	if err != nil {
		http.Error(w, "Неверное имя или пароль", http.StatusUnauthorized)
		return
	}
	if err = bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(user.Password)); err != nil {
		http.Error(w, "Неверное имя или пароль", http.StatusUnauthorized)
		return
	}

	sessionToken := uuid.NewString()

	err = rdb.Set(ctx, "session:"+sessionToken, user.Username, 24*time.Hour).Err()
	if err != nil {
		http.Error(w, "Не удалось создать сессию", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    sessionToken,
		Expires:  time.Now().Add(24 * time.Hour),
		HttpOnly: true,
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"username": user.Username})
}

func logoutUser(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("session_token")
	if err != nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	rdb.Del(ctx, "session:"+cookie.Value)

	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    "",
		Expires:  time.Now().Add(-time.Hour),
		HttpOnly: true,
	})
	w.WriteHeader(http.StatusOK)
}

func checkSession(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(userContextKey).(string)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"username": userID})
}

func registerUser(w http.ResponseWriter, r *http.Request) {
	var user User
	if err := json.NewDecoder(r.Body).Decode(&user); err != nil {
		http.Error(w, "Неверный формат запроса", http.StatusBadRequest)
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(user.Password), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, "Не удалось обработать пароль", http.StatusInternalServerError)
		return
	}

	userID := user.Username

	exists, err := rdb.Exists(ctx, "user:"+userID).Result()
	if err != nil {
		http.Error(w, "Ошибка сервера", http.StatusInternalServerError)
		return
	}
	if exists == 1 {
		http.Error(w, "Пользователь с таким именем уже существует", http.StatusConflict)
		return
	}

	err = rdb.HSet(ctx, "user:"+userID, "password", string(hashedPassword)).Err()
	if err != nil {
		http.Error(w, "Не удалось сохранить пользователя", http.StatusInternalServerError)
		return
	}
	fmt.Fprintf(w, "Пользователь %s успешно зарегистрирован!", userID)
}

func submitScore(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(userContextKey).(string)

	var submission struct {
		Score float64 `json:"score"`
		Game  string  `json:"game"`
	}
	if err := json.NewDecoder(r.Body).Decode(&submission); err != nil {
		http.Error(w, "Неверный формат запроса", http.StatusBadRequest)
		return
	}

	keyAllTime := fmt.Sprintf("leaderboard:%s:all-time", submission.Game)
	year, week := time.Now().ISOWeek()
	keyWeekly := fmt.Sprintf("leaderboard:%s:%d-W%02d", submission.Game, year, week)
	keyDaily := fmt.Sprintf("leaderboard:%s:%s", submission.Game, time.Now().Format("2006-01-02"))
	member := &redis.Z{Score: submission.Score, Member: userID}
	rdb.ZAdd(ctx, keyAllTime, member)
	rdb.ZAdd(ctx, keyWeekly, member)
	rdb.ZAdd(ctx, keyDaily, member)
	rdb.Expire(ctx, keyWeekly, 8*24*time.Hour)
	rdb.Expire(ctx, keyDaily, 2*24*time.Hour)

	fmt.Fprintf(w, "Счёт для %s в игре '%s' обновлён: %.2f", userID, submission.Game, submission.Score)
}

func getLeaderboard(w http.ResponseWriter, r *http.Request) {
	game := r.URL.Query().Get("game")
	period := r.URL.Query().Get("period")

	if game == "" {
		game = "global"
	}
	if period == "" {
		period = "all-time"
	}

	var leaderboardKey string
	now := time.Now()

	switch period {
	case "daily":
		leaderboardKey = fmt.Sprintf("leaderboard:%s:%s", game, now.Format("2006-01-02"))
	case "weekly":
		year, week := now.ISOWeek()
		leaderboardKey = fmt.Sprintf("leaderboard:%s:%d-W%02d", game, year, week)
	default: // all-time
		leaderboardKey = fmt.Sprintf("leaderboard:%s:all-time", game)
	}

	results, err := rdb.ZRevRangeWithScores(ctx, leaderboardKey, 0, 9).Result()
	if err != nil {
		http.Error(w, "Не удалось получить таблицу лидеров", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(results)
}

func getUserRank(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(userContextKey).(string)
	game := r.URL.Query().Get("game")
	period := r.URL.Query().Get("period")

	if game == "" || period == "" {
		http.Error(w, "Нужно указать game и period", http.StatusBadRequest)
		return
	}

	var leaderboardKey string
	now := time.Now()
	switch period {
	case "daily":
		leaderboardKey = fmt.Sprintf("leaderboard:%s:%s", game, now.Format("2006-01-02"))
	case "weekly":
		year, week := now.ISOWeek()
		leaderboardKey = fmt.Sprintf("leaderboard:%s:%d-W%02d", game, year, week)
	default:
		leaderboardKey = fmt.Sprintf("leaderboard:%s:all-time", game)
	}

	rank, err := rdb.ZRevRank(ctx, leaderboardKey, userID).Result()
	if err == redis.Nil {
		http.Error(w, "Пользователь не найден в этой таблице лидеров", http.StatusNotFound)
		return
	}

	score, err := rdb.ZScore(ctx, leaderboardKey, userID).Result()
	if err != nil {
		http.Error(w, "Не удалось получить очки пользователя", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"rank":  rank + 1,
		"score": score,
	})
}
