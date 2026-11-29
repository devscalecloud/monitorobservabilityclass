package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	sessionCookie = "ecommerce_session"
	cartCookie    = "ecommerce_cart"
	maxQuantity   = 99
)

// ---------------------------------------------------------------------------
// Configuration: everything comes from environment variables, so the same image
// runs under `go run`, `docker run` and Kubernetes. In Kubernetes these values
// are injected from k8s/configmap.yaml and k8s/secret.yaml.
// ---------------------------------------------------------------------------

type Config struct {
	// Non-sensitive settings (ConfigMap).
	Port           string
	AppEnv         string
	StoreName      string
	PromoBanner    string
	CurrencySymbol string
	SessionTTL     time.Duration

	// Sensitive settings (Secret).
	Username      string
	Password      string
	SessionSecret []byte
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func loadConfig() Config {
	ttlMinutes, err := strconv.Atoi(getenv("SESSION_TTL_MINUTES", "60"))
	if err != nil || ttlMinutes <= 0 {
		log.Printf("invalid SESSION_TTL_MINUTES, using 60")
		ttlMinutes = 60
	}

	secret := []byte(os.Getenv("SESSION_SECRET"))
	if len(secret) == 0 {
		// Fine for one local process. With several replicas every pod would get
		// a different key and reject the others' cookies, so Kubernetes must
		// provide a shared value through the Secret.
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			log.Fatalf("generate session secret: %v", err)
		}
		log.Printf("SESSION_SECRET not set, generated a temporary one for this process")
	}

	return Config{
		Port:           getenv("PORT", "8080"),
		AppEnv:         getenv("APP_ENV", "local"),
		StoreName:      getenv("STORE_NAME", "Oladapo Store"),
		PromoBanner:    getenv("PROMO_BANNER", "Free delivery on orders over $100"),
		CurrencySymbol: getenv("CURRENCY_SYMBOL", "$"),
		SessionTTL:     time.Duration(ttlMinutes) * time.Minute,
		Username:       getenv("APP_USERNAME", "dapo"),
		Password:       getenv("APP_PASSWORD", "xxxxxxxxxxxxx"),
		SessionSecret:  secret,
	}
}

// ---------------------------------------------------------------------------
// In-memory database. It is rebuilt whenever a process starts and is identical
// in every replica, because it is only seeded from code and configuration.
// ---------------------------------------------------------------------------

type Product struct {
	ID          int
	Name        string
	Category    string
	Description string
	Emoji       string
	PriceCents  int
}

type MemoryDB struct {
	users    map[string]string // username -> password
	products []Product
}

func newMemoryDB(cfg Config) *MemoryDB {
	return &MemoryDB{
		users: map[string]string{cfg.Username: cfg.Password},
		products: []Product{
			{1, "Trail Runner Sneakers", "Footwear", "Light, grippy and ready for long days on your feet.", "👟", 8900},
			{2, "Everyday Backpack", "Bags", "Padded laptop sleeve and room for everything else.", "🎒", 6500},
			{3, "Studio Headphones", "Audio", "Wireless, noise-cancelling, 40 hours of battery.", "🎧", 12900},
			{4, "Field Watch", "Accessories", "Scratch-resistant glass on a soft leather strap.", "⌚", 15500},
			{5, "Classic Denim Jacket", "Clothing", "Mid-weight denim that gets better with every wear.", "🧥", 7400},
			{6, "Pour-Over Coffee Set", "Home", "Glass dripper, kettle and a month of filters.", "☕", 4200},
			{7, "Pocket Camera", "Electronics", "A 4K camera small enough for any jacket pocket.", "📷", 21900},
			{8, "Polarised Sunglasses", "Accessories", "Lightweight frames with full UV protection.", "🕶️", 3800},
		},
	}
}

func (db *MemoryDB) authenticate(username, password string) bool {
	stored, ok := db.users[username]
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(password)) == 1
}

func (db *MemoryDB) userExists(username string) bool {
	_, ok := db.users[username]
	return ok
}

func (db *MemoryDB) product(id int) (Product, bool) {
	for _, p := range db.products {
		if p.ID == id {
			return p, true
		}
	}
	return Product{}, false
}

// ---------------------------------------------------------------------------
// Signed cookies. The session and cart live in the browser instead of in a pod,
// so any replica behind the load balancer can serve any request.
// ---------------------------------------------------------------------------

func (a *App) signature(name, encoded string) string {
	mac := hmac.New(sha256.New, a.cfg.SessionSecret)
	mac.Write([]byte(name + "\x00" + encoded))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *App) setSignedCookie(w http.ResponseWriter, name, value string) {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(value))
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    encoded + "." + a.signature(name, encoded),
		Path:     "/",
		MaxAge:   int(a.cfg.SessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *App) readSignedCookie(r *http.Request, name string) (string, bool) {
	cookie, err := r.Cookie(name)
	if err != nil {
		return "", false
	}
	parts := strings.SplitN(cookie.Value, ".", 2)
	if len(parts) != 2 || !hmac.Equal([]byte(parts[1]), []byte(a.signature(name, parts[0]))) {
		return "", false
	}
	value, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	return string(value), true
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
}

func (a *App) currentUser(r *http.Request) string {
	value, ok := a.readSignedCookie(r, sessionCookie)
	if !ok {
		return ""
	}
	parts := strings.SplitN(value, "|", 2)
	if len(parts) != 2 {
		return ""
	}
	expires, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > expires || !a.db.userExists(parts[1]) {
		return ""
	}
	return parts[1]
}

// Cart is stored as "productID:quantity,productID:quantity".
func (a *App) readCart(r *http.Request) map[int]int {
	cart := map[int]int{}
	value, ok := a.readSignedCookie(r, cartCookie)
	if !ok || value == "" {
		return cart
	}
	for _, item := range strings.Split(value, ",") {
		parts := strings.SplitN(item, ":", 2)
		if len(parts) != 2 {
			continue
		}
		id, idErr := strconv.Atoi(parts[0])
		quantity, quantityErr := strconv.Atoi(parts[1])
		if idErr != nil || quantityErr != nil || quantity <= 0 {
			continue
		}
		if _, exists := a.db.product(id); exists {
			cart[id] = quantity
		}
	}
	return cart
}

func (a *App) writeCart(w http.ResponseWriter, cart map[int]int) {
	if len(cart) == 0 {
		clearCookie(w, cartCookie)
		return
	}
	ids := make([]int, 0, len(cart))
	for id := range cart {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	items := make([]string, 0, len(ids))
	for _, id := range ids {
		items = append(items, fmt.Sprintf("%d:%d", id, cart[id]))
	}
	a.setSignedCookie(w, cartCookie, strings.Join(items, ","))
}

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

type App struct {
	cfg      Config
	db       *MemoryDB
	tmpl     *template.Template
	hostname string
	podIP    string
}

type CartLine struct {
	Product       Product
	Quantity      int
	SubtotalCents int
}

type PageData struct {
	StoreName   string
	PromoBanner string
	AppEnv      string
	Hostname    string
	PodIP       string
	Username    string
	CartCount   int
	Error       string
	Notice      string
	Products    []Product
	Lines       []CartLine
	TotalCents  int
	OrderID     string
}

func (a *App) page(r *http.Request, username string) PageData {
	data := PageData{
		StoreName:   a.cfg.StoreName,
		PromoBanner: a.cfg.PromoBanner,
		AppEnv:      a.cfg.AppEnv,
		Hostname:    a.hostname,
		PodIP:       a.podIP,
		Username:    username,
	}
	for _, quantity := range a.readCart(r) {
		data.CartCount += quantity
	}
	return data
}

func (a *App) render(w http.ResponseWriter, name string, status int, data PageData) {
	var buf bytes.Buffer
	if err := a.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

func (a *App) requireLogin(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		username := a.currentUser(r)
		if username == "" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r, username)
	}
}

func postOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

func (a *App) handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/shop", http.StatusSeeOther)
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if a.currentUser(r) != "" {
			http.Redirect(w, r, "/shop", http.StatusSeeOther)
			return
		}
		a.render(w, "login.html", http.StatusOK, a.page(r, ""))
	case http.MethodPost:
		username := strings.TrimSpace(r.FormValue("username"))
		if !a.db.authenticate(username, r.FormValue("password")) {
			log.Printf("failed login attempt for username %q", username)
			data := a.page(r, "")
			data.Error = "Incorrect username or password."
			a.render(w, "login.html", http.StatusUnauthorized, data)
			return
		}
		expires := time.Now().Add(a.cfg.SessionTTL).Unix()
		a.setSignedCookie(w, sessionCookie, fmt.Sprintf("%d|%s", expires, username))
		http.Redirect(w, r, "/shop", http.StatusSeeOther)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	clearCookie(w, sessionCookie)
	clearCookie(w, cartCookie)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (a *App) handleShop(w http.ResponseWriter, r *http.Request, username string) {
	data := a.page(r, username)
	data.Products = a.db.products
	if id, err := strconv.Atoi(r.URL.Query().Get("added")); err == nil {
		if product, ok := a.db.product(id); ok {
			data.Notice = product.Name + " added to your cart."
		}
	}
	a.render(w, "shop.html", http.StatusOK, data)
}

func (a *App) handleCartAdd(w http.ResponseWriter, r *http.Request, _ string) {
	id, err := strconv.Atoi(r.FormValue("product_id"))
	if err != nil {
		http.Error(w, "Invalid product", http.StatusBadRequest)
		return
	}
	if _, ok := a.db.product(id); !ok {
		http.Error(w, "Invalid product", http.StatusBadRequest)
		return
	}
	cart := a.readCart(r)
	if cart[id] < maxQuantity {
		cart[id]++
	}
	a.writeCart(w, cart)
	http.Redirect(w, r, "/shop?added="+strconv.Itoa(id), http.StatusSeeOther)
}

func (a *App) handleCartUpdate(w http.ResponseWriter, r *http.Request, _ string) {
	id, idErr := strconv.Atoi(r.FormValue("product_id"))
	quantity, quantityErr := strconv.Atoi(r.FormValue("quantity"))
	if idErr != nil || quantityErr != nil {
		http.Error(w, "Invalid cart update", http.StatusBadRequest)
		return
	}
	cart := a.readCart(r)
	switch {
	case quantity <= 0:
		delete(cart, id)
	case quantity > maxQuantity:
		cart[id] = maxQuantity
	default:
		cart[id] = quantity
	}
	if _, ok := a.db.product(id); !ok {
		delete(cart, id)
	}
	a.writeCart(w, cart)
	http.Redirect(w, r, "/cart", http.StatusSeeOther)
}

// cartLines lists the cart in catalogue order with its total.
func (a *App) cartLines(cart map[int]int) ([]CartLine, int) {
	var lines []CartLine
	total := 0
	for _, product := range a.db.products {
		quantity, ok := cart[product.ID]
		if !ok {
			continue
		}
		subtotal := product.PriceCents * quantity
		lines = append(lines, CartLine{product, quantity, subtotal})
		total += subtotal
	}
	return lines, total
}

func (a *App) handleCart(w http.ResponseWriter, r *http.Request, username string) {
	data := a.page(r, username)
	data.Lines, data.TotalCents = a.cartLines(a.readCart(r))
	a.render(w, "cart.html", http.StatusOK, data)
}

func (a *App) handleCheckout(w http.ResponseWriter, r *http.Request, username string) {
	data := a.page(r, username)
	data.Lines, data.TotalCents = a.cartLines(a.readCart(r))
	if len(data.Lines) == 0 {
		http.Redirect(w, r, "/cart", http.StatusSeeOther)
		return
	}
	suffix := make([]byte, 3)
	if _, err := rand.Read(suffix); err != nil {
		log.Printf("generate order id: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	data.OrderID = "DS-" + strings.ToUpper(hex.EncodeToString(suffix))
	data.CartCount = 0
	clearCookie(w, cartCookie)
	log.Printf("order %s placed by %s", data.OrderID, username)
	a.render(w, "order.html", http.StatusOK, data)
}

// handleHealth backs the Deployment's liveness and readiness probes.
func handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "ok")
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			log.Printf("%s %s", r.Method, r.URL.Path)
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleHome)
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/login", a.handleLogin)
	mux.HandleFunc("/logout", postOnly(a.handleLogout))
	mux.HandleFunc("/shop", a.requireLogin(a.handleShop))
	mux.HandleFunc("/cart", a.requireLogin(a.handleCart))
	mux.HandleFunc("/cart/add", postOnly(a.requireLogin(a.handleCartAdd)))
	mux.HandleFunc("/cart/update", postOnly(a.requireLogin(a.handleCartUpdate)))
	mux.HandleFunc("/checkout", postOnly(a.requireLogin(a.handleCheckout)))
	return logRequests(mux)
}

// ---------------------------------------------------------------------------
// Startup and graceful shutdown
// ---------------------------------------------------------------------------

func podIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "unavailable"
	}
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() && ipNet.IP.To4() != nil {
			return ipNet.IP.String()
		}
	}
	return "unavailable"
}

func main() {
	cfg := loadConfig()

	tmpl, err := template.New("").Funcs(template.FuncMap{
		"add": func(a, b int) int { return a + b },
		"money": func(cents int) string {
			return fmt.Sprintf("%s%d.%02d", cfg.CurrencySymbol, cents/100, cents%100)
		},
	}).ParseGlob("templates/*.html")
	if err != nil {
		log.Fatalf("load templates (run from the project directory): %v", err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}

	app := &App{cfg: cfg, db: newMemoryDB(cfg), tmpl: tmpl, hostname: hostname, podIP: podIP()}
	server := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      app.routes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("%s listening on :%s (env=%s, host=%s)", cfg.StoreName, cfg.Port, cfg.AppEnv, hostname)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	// Kubernetes sends SIGTERM when it replaces a pod. Finish in-flight requests
	// so rolling updates do not drop customers.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	log.Printf("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		log.Printf("shutdown: %v", err)
	}
}
