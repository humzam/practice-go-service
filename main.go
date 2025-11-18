package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/bradfitz/gomemcache/memcache"
	httptrace "gopkg.in/DataDog/dd-trace-go.v1/contrib/net/http"
	"gopkg.in/DataDog/dd-trace-go.v1/ddtrace/tracer"
)

var (
	mc           *memcache.Client
	urlStore     = make(map[string]string) // shortCode -> longURL
	reverseStore = make(map[string]string) // longURL -> shortCode
	storeMutex   sync.RWMutex
	statsdClient *statsd.Client
	requestCount int64
	cacheHits    int64
	cacheMisses  int64
)

type ShortenRequest struct {
	URL string `json:"url"`
}

type ShortenResponse struct {
	ShortCode string `json:"short_code"`
	ShortURL  string `json:"short_url"`
	LongURL   string `json:"long_url"`
}

type StatsResponse struct {
	TotalRequests int64   `json:"total_requests"`
	CacheHits     int64   `json:"cache_hits"`
	CacheMisses   int64   `json:"cache_misses"`
	CacheHitRate  float64 `json:"cache_hit_rate"`
	URLsStored    int     `json:"urls_stored"`
}

func main() {
	// Initialize memcached
	mc = memcache.New("localhost:11211")
	if err := mc.Ping(); err != nil {
		log.Printf("⚠️  Memcached not available: %v (continuing without cache)", err)
	} else {
		log.Println("✅ Connected to memcached")
	}

	// Initialize StatsD client
	var err error
	statsdClient, err = statsd.New("127.0.0.1:8125")
	if err != nil {
		log.Printf("⚠️  StatsD client error: %v", err)
	} else {
		log.Println("✅ Connected to StatsD")
	}
	defer statsdClient.Close()

	// Start Datadog tracer
	tracer.Start(
		tracer.WithServiceName("url-shortener"),
		tracer.WithEnv("local"),
	)
	defer tracer.Stop()
	log.Println("✅ Datadog APM enabled")

	// Setup routes with tracing
	mux := httptrace.NewServeMux()
	mux.HandleFunc("/", homeHandler)
	mux.HandleFunc("/shorten", shortenHandler)
	mux.HandleFunc("/s/", redirectHandler)
	mux.HandleFunc("/stats", statsHandler)
	mux.HandleFunc("/health", healthHandler)

	// Add to your route setup in main():
	mux.HandleFunc("/error", errorHandler)

	log.Println("🚀 URL Shortener running on http://localhost:8080")
	log.Println("   POST /shorten - Shorten a URL")
	log.Println("   GET /s/{code} - Redirect to long URL")
	log.Println("   GET /stats - View statistics")
	log.Println("   GET /health - Health check")

	http.ListenAndServe(":8080", mux)
}

func homeHandler(w http.ResponseWriter, r *http.Request) {
	requestCount++

	html := `
	<!DOCTYPE html>
	<html>
	<head><title>URL Shortener</title></head>
	<body>
		<h1>🔗 URL Shortener Service</h1>
		<h2>API Endpoints:</h2>
		<ul>
			<li><code>POST /shorten</code> - Shorten a URL</li>
			<li><code>GET /s/{code}</code> - Redirect to original URL</li>
			<li><code>GET /stats</code> - View service statistics</li>
			<li><code>GET /health</code> - Health check</li>
		</ul>
		<h3>Example:</h3>
		<pre>curl -X POST http://localhost:8080/shorten \
  -H "Content-Type: application/json" \
  -d '{"url":"https://www.example.com/very/long/url"}'</pre>
	</body>
	</html>
	`
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(html))
}

func shortenHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	requestCount++

	// Custom metric: request received
	if statsdClient != nil {
		statsdClient.Incr("url_shortener.requests", []string{"endpoint:shorten"}, 1)
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req ShortenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	if req.URL == "" {
		http.Error(w, "URL is required", http.StatusBadRequest)
		return
	}

	// Check if URL already shortened (check reverse map first)
	storeMutex.RLock()
	shortCode, exists := reverseStore[req.URL]
	storeMutex.RUnlock()

	if !exists {
		// Generate short code
		shortCode = generateShortCode(req.URL)

		// Store in memory
		storeMutex.Lock()
		urlStore[shortCode] = req.URL
		reverseStore[req.URL] = shortCode
		storeMutex.Unlock()

		// Store in cache
		cacheKey := fmt.Sprintf("url:%s", shortCode)
		if mc != nil {
			mc.Set(&memcache.Item{
				Key:        cacheKey,
				Value:      []byte(req.URL),
				Expiration: 3600, // 1 hour
			})
		}

		log.Printf("Created short code: %s -> %s", shortCode, req.URL)
	}

	response := ShortenResponse{
		ShortCode: shortCode,
		ShortURL:  fmt.Sprintf("http://localhost:8080/s/%s", shortCode),
		LongURL:   req.URL,
	}

	// Custom metric: URL shortened
	if statsdClient != nil {
		statsdClient.Incr("url_shortener.urls_shortened", []string{}, 1)
		statsdClient.Timing("url_shortener.shorten_duration", time.Since(start), []string{}, 1)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func redirectHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	requestCount++

	// Extract short code from URL
	shortCode := r.URL.Path[len("/s/"):]
	if shortCode == "" {
		http.Error(w, "Short code required", http.StatusBadRequest)
		return
	}

	// Custom metric: redirect request
	if statsdClient != nil {
		statsdClient.Incr("url_shortener.redirects", []string{"endpoint:redirect"}, 1)
	}

	var longURL string
	cacheKey := fmt.Sprintf("url:%s", shortCode)

	// Try cache first
	if mc != nil {
		item, err := mc.Get(cacheKey)
		if err == nil {
			longURL = string(item.Value)
			cacheHits++
			if statsdClient != nil {
				statsdClient.Incr("url_shortener.cache_hits", []string{}, 1)
			}
			log.Printf("Cache HIT for %s", shortCode)
		} else if err == memcache.ErrCacheMiss {
			cacheMisses++
			if statsdClient != nil {
				statsdClient.Incr("url_shortener.cache_misses", []string{}, 1)
			}
			log.Printf("Cache MISS for %s", shortCode)
		}
	}

	// Fallback to in-memory store
	if longURL == "" {
		storeMutex.RLock()
		var exists bool
		longURL, exists = urlStore[shortCode]
		storeMutex.RUnlock()

		if !exists {
			http.Error(w, "Short code not found", http.StatusNotFound)
			return
		}

		// Populate cache for next time
		if mc != nil {
			mc.Set(&memcache.Item{
				Key:        cacheKey,
				Value:      []byte(longURL),
				Expiration: 3600,
			})
		}
	}

	// Custom metric: redirect duration
	if statsdClient != nil {
		statsdClient.Timing("url_shortener.redirect_duration", time.Since(start), []string{}, 1)
	}

	log.Printf("Redirecting %s -> %s", shortCode, longURL)
	http.Redirect(w, r, longURL, http.StatusFound)
}

func statsHandler(w http.ResponseWriter, r *http.Request) {
	requestCount++

	storeMutex.RLock()
	urlCount := len(urlStore)
	storeMutex.RUnlock()

	var hitRate float64
	totalCache := cacheHits + cacheMisses
	if totalCache > 0 {
		hitRate = float64(cacheHits) / float64(totalCache) * 100
	}

	stats := StatsResponse{
		TotalRequests: requestCount,
		CacheHits:     cacheHits,
		CacheMisses:   cacheMisses,
		CacheHitRate:  hitRate,
		URLsStored:    urlCount,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	health := map[string]interface{}{
		"status":    "healthy",
		"memcached": mc != nil && mc.Ping() == nil,
		"timestamp": time.Now().Unix(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(health)
}

func generateShortCode(url string) string {
	hash := md5.Sum([]byte(url + time.Now().String()))
	return hex.EncodeToString(hash[:])[:8]
}

// Add this function:
func errorHandler(w http.ResponseWriter, r *http.Request) {
	requestCount++

	// Send custom error metric
	if statsdClient != nil {
		statsdClient.Incr("url_shortener.errors", []string{"type:intentional"}, 1)
	}

	// Simulate different error types based on query param
	errorType := r.URL.Query().Get("type")

	switch errorType {
	case "panic":
		panic("Intentional panic for testing!")
	case "500":
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	case "timeout":
		time.Sleep(5 * time.Second)
		http.Error(w, "Request timeout", http.StatusRequestTimeout)
	default:
		http.Error(w, "Bad request - intentional error", http.StatusBadRequest)
	}
}
