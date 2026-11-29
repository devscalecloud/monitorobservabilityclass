package main

// This is the same e-commerce app as ../k8secommerce/main.go, instrumented
// with OpenTelemetry. Every change made for observability is marked [OTel],
// so you can find them all with:   grep -n "\[OTel\]" *.go
//
// The SDK setup (exporters, providers, custom metrics) lives in telemetry.go.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp" // [OTel]
	"go.opentelemetry.io/otel/attribute"                            // [OTel]
	"go.opentelemetry.io/otel/codes"                                // [OTel]
	"go.opentelemetry.io/otel/metric"                               // [OTel]
	semconv "go.opentelemetry.io/otel/semconv/v1.39.0"              // [OTel]
	"go.opentelemetry.io/otel/trace"                                // [OTel]
)

const (
	sessionCookie = "ecommerce_session"
	cartCookie    = "ecommerce_cart"
	maxQuantity   = 99
)

// ---------------------------------------------------------------------------
// Configuration: everything comes from environment variables, so the same image
// runs under `go run`, `docker run` and Kubernetes.
// ---------------------------------------------------------------------------

type Config struct {
	// Non-sensitive settings (ConfigMap).
	Port           string
	AppEnv         string
	StoreName      string
	PromoBanner    string
	CurrencySymbol string
	SessionTTL     time.Duration

	// [OTel] Demo knob: share of checkouts the fake payment gateway declines,
	// so there are real 5xx errors to see on the error-rate graph.
	PaymentFailureRate float64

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
		slog.Warn("invalid SESSION_TTL_MINUTES, using 60")
		ttlMinutes = 60
	}

	failureRate, err := strconv.ParseFloat(getenv("PAYMENT_FAILURE_RATE", "0.1"), 64)
	if err != nil || failureRate < 0 || failureRate > 1 {
		slog.Warn("invalid PAYMENT_FAILURE_RATE, using 0.1")
		failureRate = 0.1
	}

	secret := []byte(os.Getenv("SESSION_SECRET"))
	if len(secret) == 0 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			fatal("generate session secret", err)
		}
		slog.Info("SESSION_SECRET not set, generated a temporary one for this process")
	}

	return Config{
		Port:               getenv("PORT", "8080"),
		AppEnv:             getenv("APP_ENV", "local"),
		StoreName:          getenv("STORE_NAME", "Chimezie Store"),
		PromoBanner:        getenv("PROMO_BANNER", "Free delivery on orders over $100"),
		CurrencySymbol:     getenv("CURRENCY_SYMBOL", "$"),
		SessionTTL:         time.Duration(ttlMinutes) * time.Minute,
		PaymentFailureRate: failureRate,
		Username:           getenv("APP_USERNAME", "dapo"),
		Password:           getenv("APP_PASSWORD", "xxxxxxxxxxxxx"),
		SessionSecret:      secret,
	}
}

func fatal(msg string, err error) {
	slog.Error(msg, "error", err)
	os.Exit(1)
}

// ---------------------------------------------------------------------------
// In-memory database.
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
// Signed cookies.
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
	tel      *Telemetry // [OTel] tracer + business metrics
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

func (a *App) render(w http.ResponseWriter, r *http.Request, name string, status int, data PageData) {
	// [OTel] A child span: shows how much of each request is spent rendering HTML.
	ctx, span := a.tel.tracer.Start(r.Context(), "template.render",
		trace.WithAttributes(attribute.String("template.name", name)))
	defer span.End()

	var buf bytes.Buffer
	if err := a.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		span.RecordError(err)                    // [OTel]
		span.SetStatus(codes.Error, err.Error()) // [OTel]
		slog.ErrorContext(ctx, "render failed", "template", name, "error", err)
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
		// [OTel] Tag the request's span with who made it.
		trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("app.user", username))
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
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		if a.currentUser(r) != "" {
			http.Redirect(w, r, "/shop", http.StatusSeeOther)
			return
		}
		a.render(w, r, "login.html", http.StatusOK, a.page(r, ""))
	case http.MethodPost:
		username := strings.TrimSpace(r.FormValue("username"))

		// [OTel] Child span around the credential check.
		_, span := a.tel.tracer.Start(ctx, "auth.authenticate",
			trace.WithAttributes(attribute.String("app.user", username)))
		ok := a.db.authenticate(username, r.FormValue("password"))
		span.SetAttributes(attribute.Bool("auth.success", ok))
		span.End()

		if !ok {
			// [OTel] Business metric + structured log (linked to this trace).
			a.tel.loginAttempts.Add(ctx, 1, metric.WithAttributes(attribute.String("login.result", "failure")))
			slog.WarnContext(ctx, "login failed", "username", username)
			data := a.page(r, "")
			data.Error = "Incorrect username or password."
			a.render(w, r, "login.html", http.StatusUnauthorized, data)
			return
		}
		a.tel.loginAttempts.Add(ctx, 1, metric.WithAttributes(attribute.String("login.result", "success"))) // [OTel]
		slog.InfoContext(ctx, "login succeeded", "username", username)                                      // [OTel]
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
	a.render(w, r, "shop.html", http.StatusOK, data)
}

func (a *App) handleCartAdd(w http.ResponseWriter, r *http.Request, username string) {
	ctx := r.Context()
	span := trace.SpanFromContext(ctx) // [OTel] the HTTP span otelhttp created for this request

	id, err := strconv.Atoi(r.FormValue("product_id"))
	if err != nil {
		slog.WarnContext(ctx, "cart add rejected: product_id is not a number", "product_id", r.FormValue("product_id")) // [OTel]
		http.Error(w, "Invalid product", http.StatusBadRequest)
		return
	}
	product, ok := a.db.product(id)
	if !ok {
		slog.WarnContext(ctx, "cart add rejected: unknown product", "product_id", id) // [OTel]
		http.Error(w, "Invalid product", http.StatusBadRequest)
		return
	}
	cart := a.readCart(r)
	if cart[id] < maxQuantity {
		cart[id]++
	}
	a.writeCart(w, cart)

	// [OTel] Attributes and an event on the span, plus a business metric.
	span.SetAttributes(attribute.Int("product.id", product.ID), attribute.String("product.name", product.Name))
	span.AddEvent("cart.item_added", trace.WithAttributes(attribute.Int("cart.quantity", cart[id])))
	a.tel.cartAdditions.Add(ctx, 1, metric.WithAttributes(
		attribute.String("product.name", product.Name),
		attribute.String("product.category", product.Category),
	))
	slog.InfoContext(ctx, "item added to cart", "username", username, "product", product.Name, "quantity", cart[id])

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
	a.render(w, r, "cart.html", http.StatusOK, data)
}

func (a *App) handleCheckout(w http.ResponseWriter, r *http.Request, username string) {
	// [OTel] One span for the whole checkout, with payment as a child span:
	//   POST /checkout
	//   └── checkout.place_order
	//       ├── payment.authorize
	//       └── template.render
	ctx, span := a.tel.tracer.Start(r.Context(), "checkout.place_order")
	defer span.End()
	r = r.WithContext(ctx)

	data := a.page(r, username)
	data.Lines, data.TotalCents = a.cartLines(a.readCart(r))
	if len(data.Lines) == 0 {
		http.Redirect(w, r, "/cart", http.StatusSeeOther)
		return
	}
	suffix := make([]byte, 3)
	if _, err := rand.Read(suffix); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "generate order id")
		slog.ErrorContext(ctx, "generate order id failed", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	orderID := "DS-" + strings.ToUpper(hex.EncodeToString(suffix))
	items := data.CartCount
	totalUSD := float64(data.TotalCents) / 100

	span.SetAttributes(
		attribute.String("order.id", orderID),
		attribute.Int("order.items", items),
		attribute.Float64("order.total_usd", totalUSD),
	)

	if err := a.authorizePayment(ctx, orderID, totalUSD); err != nil {
		// [OTel] Mark the span as failed, count it, and log it with the trace ID.
		span.RecordError(err)
		span.SetStatus(codes.Error, "payment failed")
		a.tel.orders.Add(ctx, 1, metric.WithAttributes(attribute.String("order.status", "payment_failed")))
		slog.ErrorContext(ctx, "checkout failed", "order_id", orderID, "username", username,
			"total_usd", totalUSD, "error", err)

		data.Error = "Payment failed: " + err.Error() + ". Your cart is saved, please try again."
		a.render(w, r, "cart.html", http.StatusBadGateway, data)
		return
	}

	data.OrderID = orderID
	data.CartCount = 0
	clearCookie(w, cartCookie)

	// [OTel] Business metrics: how many orders, how big, how valuable.
	a.tel.orders.Add(ctx, 1, metric.WithAttributes(attribute.String("order.status", "placed")))
	a.tel.orderValue.Record(ctx, totalUSD)
	a.tel.orderItems.Record(ctx, int64(items))
	span.AddEvent("order.placed")
	slog.InfoContext(ctx, "order placed", "order_id", orderID, "username", username,
		"items", items, "total_usd", totalUSD)

	a.render(w, r, "order.html", http.StatusOK, data)
}

// authorizePayment pretends to call an external payment provider. [OTel]
// It is slow, sometimes very slow, and sometimes declines, which is exactly
// the kind of dependency you want traces and latency histograms for.
func (a *App) authorizePayment(ctx context.Context, orderID string, totalUSD float64) error {
	ctx, span := a.tel.tracer.Start(ctx, "payment.authorize",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("payment.provider", "fakepay"),
			attribute.String("order.id", orderID),
			attribute.Float64("payment.amount_usd", totalUSD),
		))
	defer span.End()
	start := time.Now()

	delay := time.Duration(50+mrand.IntN(250)) * time.Millisecond
	if mrand.Float64() < 0.05 { // 1 in 20 calls hits a slow gateway: shows up in p95/p99
		delay += time.Duration(800+mrand.IntN(1200)) * time.Millisecond
	}
	time.Sleep(delay)

	result := "approved"
	var err error
	if mrand.Float64() < a.cfg.PaymentFailureRate {
		result = "declined"
		err = errors.New("payment gateway declined the transaction")
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("payment.result", result))
	a.tel.paymentDuration.Record(ctx, time.Since(start).Seconds(),
		metric.WithAttributes(attribute.String("payment.result", result)))
	return err
}

// handleHealth backs the Deployment's liveness and readiness probes.
func handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "ok")
}

// statusRecorder remembers the status code a handler wrote. [OTel]
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// observeRequests runs inside the otelhttp span for every request. [OTel]
//   - adds http.route to the HTTP metrics, so latency/errors can be broken
//     down per endpoint ("/cart/add") instead of lumped together
//   - writes one structured access log line per request, with its trace_id
//
// Compare its output with the base app's `GET /shop` lines.
func observeRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		// http.ServeMux fills in r.Pattern once it has picked a route.
		route := r.Pattern
		if route != "" {
			// Metrics: add http.route so we can graph per endpoint.
			if labeler, ok := otelhttp.LabelerFromContext(r.Context()); ok {
				labeler.Add(semconv.HTTPRoute(route))
			}
			// Trace: tag the server span with its route too. Datadog builds the
			// resource name ("POST /checkout") from this attribute.
			trace.SpanFromContext(r.Context()).SetAttributes(semconv.HTTPRoute(route))
		}

		level := slog.LevelInfo
		switch {
		case rec.status >= 500:
			level = slog.LevelError
		case rec.status >= 400:
			level = slog.LevelWarn
		}
		slog.Log(r.Context(), level, "request completed",
			"method", r.Method,
			"path", r.URL.Path,
			"route", route,
			"status", rec.status,
			"duration_ms", float64(time.Since(start).Microseconds())/1000,
		)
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

	// [OTel] This one wrapper gives every request:
	//   - a server span (trace) named after its route, e.g. "POST /cart/add"
	//   - http.server.request.duration  (histogram: count, error rate, latency)
	//   - http.server.request.body.size / response.body.size
	// The base app's logRequests middleware is replaced by observeRequests.
	return otelhttp.NewHandler(observeRequests(mux), "http.server",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if r.Pattern != "" {
				return r.Method + " " + r.Pattern
			}
			return r.Method
		}),
		// Kubernetes probes hit /healthz constantly; they are noise, not traffic.
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" }),
	)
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

	// [OTel] Start the SDK before anything else, flush it last.
	tel, err := setupTelemetry(context.Background(), cfg)
	if err != nil {
		fatal("set up OpenTelemetry", err)
	}

	tmpl, err := template.New("").Funcs(template.FuncMap{
		"add": func(a, b int) int { return a + b },
		"money": func(cents int) string {
			return fmt.Sprintf("%s%d.%02d", cfg.CurrencySymbol, cents/100, cents%100)
		},
	}).ParseGlob("templates/*.html")
	if err != nil {
		fatal("load templates (run from the project directory)", err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}

	app := &App{cfg: cfg, db: newMemoryDB(cfg), tmpl: tmpl, tel: tel, hostname: hostname, podIP: podIP()}
	server := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      app.routes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		slog.Info("server listening", "store", cfg.StoreName, "port", cfg.Port, "env", cfg.AppEnv, "host", hostname)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fatal("server", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	slog.Info("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		slog.Error("shutdown", "error", err)
	}
	// [OTel] Flush spans, metrics and logs still buffered in memory.
	if err := tel.shutdown(ctx); err != nil {
		slog.Error("telemetry shutdown", "error", err)
	}
}
