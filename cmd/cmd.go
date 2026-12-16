package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/dta32/bandung-coffeeshop-be/cache"
	"github.com/dta32/bandung-coffeeshop-be/config"
	"github.com/dta32/bandung-coffeeshop-be/handler"
	"github.com/dta32/bandung-coffeeshop-be/middleware"
	"github.com/dta32/bandung-coffeeshop-be/repository"
	"github.com/dta32/bandung-coffeeshop-be/service"
	"github.com/exaring/otelpgx"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

const serviceName = "bandung-coffeeshop-be"

// setupTracing installs the global tracer provider that otelgin, otelpgx and
// redisotel report to, exporting spans over OTLP/HTTP to
// OTEL_EXPORTER_OTLP_ENDPOINT. OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES
// override the resource. The W3C propagator continues the FE's traceparent.
func setupTracing(ctx context.Context) (func(context.Context) error, error) {
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("otlp exporter: %w", err)
	}
	res, err := resource.New(ctx,
		resource.WithAttributes(semconv.ServiceName(serviceName)),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, fmt.Errorf("resource: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return tp.Shutdown, nil
}

// accessLog is gin's default access log line plus the request's trace id, so a
// log line in Loki links to its trace in Tempo. Registered after otelgin, which
// puts the span on the request context.
func accessLog(p gin.LogFormatterParams) string {
	traceID := ""
	if sc := trace.SpanContextFromContext(p.Request.Context()); sc.HasTraceID() {
		traceID = " trace_id=" + sc.TraceID().String()
	}
	return fmt.Sprintf("[GIN] %v | %3d | %13v | %15s | %-7s %#v%s\n%s",
		p.TimeStamp.Format("2006/01/02 - 15:04:05"),
		p.StatusCode, p.Latency, p.ClientIP, p.Method, p.Path, traceID, p.ErrorMessage,
	)
}

func main() {
	if err := godotenv.Load(); err != nil {
		log.Println("no .env file found, reading from environment")
	}

	cfg := config.Load()

	corsConfig := cors.DefaultConfig()
	corsConfig.AllowOrigins = cfg.AllowedOrigins
	corsConfig.AllowCredentials = true
	corsConfig.AllowHeaders = []string{"Origin", "Content-Length", "Content-Type", "Authorization"}
	corsConfig.AllowMethods = []string{"GET", "POST", "PUT", "DELETE"}

	if cfg.TracingEnabled() {
		shutdown, err := setupTracing(context.Background())
		if err != nil {
			log.Printf("tracing disabled: %v", err)
		} else {
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = shutdown(ctx)
			}()
			log.Println("tracing enabled")
		}
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DSN())
	if err != nil {
		log.Fatalf("invalid db config: %v", err)
	}
	// One span per query under the request's span; pool acquires are left out.
	poolCfg.ConnConfig.Tracer = otelpgx.NewTracer(otelpgx.WithTrimSQLInSpanName(), otelpgx.WithDisableAcquireTracer())
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		log.Fatalf("failed to create db pool: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(context.Background()); err != nil {
		log.Printf("db ping failed (continuing): %v", err)
	} else {
		log.Println("db connected")
	}

	locationRepo := repository.NewLocationRepository(pool)
	locationSvc := service.NewLocationService(locationRepo)
	locationHdlr := handler.NewLocationHandler(locationSvc)

	// Redis is an optional, best-effort cache: without REDIS_HOST (or with
	// Redis down) callers fall back to their source.
	var redisCache *cache.Redis
	if cfg.RedisHost != "" {
		redisCache = cache.NewRedis(cfg.RedisAddr(), cfg.RedisDB)
		defer redisCache.Close()
		if err := redisCache.Ping(context.Background()); err != nil {
			log.Printf("redis ping failed (continuing): %v", err)
		} else {
			log.Println("redis connected")
		}
	}
	if cfg.WeatherAPIKey == "" {
		log.Println("WEATHERAPI_KEY not set; weather=current searches skip the weather filter")
	}
	weatherRepo := repository.NewWeatherRepository(cfg.WeatherAPIKey)
	weatherSvc := service.NewWeatherService(weatherRepo, redisCache)

	cafeRepo := repository.NewCafeRepository(pool)
	cafeSvc := service.NewCafeService(cafeRepo, weatherSvc)
	cafeHdlr := handler.NewCafeHandler(cafeSvc)

	reviewRepo := repository.NewReviewRepository(pool)
	reviewSvc := service.NewReviewService(reviewRepo)
	reviewHdlr := handler.NewReviewHandler(reviewSvc)

	filterRepo := repository.NewFilterRepository(pool)
	filterSvc := service.NewFilterService(filterRepo)
	filterHdlr := handler.NewFilterHandler(filterSvc)

	sitemapRepo := repository.NewSitemapRepository(pool)
	sitemapSvc := service.NewSitemapService(sitemapRepo, cafeRepo, filterSvc, redisCache)
	sitemapHdlr := handler.NewSitemapHandler(sitemapSvc)

	quicksearchRepo := repository.NewQuicksearchRepository(pool)
	quicksearchSvc := service.NewQuicksearchService(quicksearchRepo)
	quicksearchHdlr := handler.NewQuicksearchHandler(quicksearchSvc)

	// Auth needs Google credentials and Redis (sessions); without either the
	// auth routes answer 503 and everyone browses anonymously.
	var googleRepo *repository.GoogleRepository
	if cfg.GoogleAuthEnabled() {
		googleRepo = repository.NewGoogleRepository(cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.AuthCallbackURL)
	} else {
		log.Println("GOOGLE_CLIENT_ID/GOOGLE_CLIENT_SECRET/PUBLIC_BASE_URL not set; auth routes respond 503")
	}
	if redisCache == nil {
		log.Println("REDIS_HOST not set; auth routes respond 503 (sessions need redis)")
	}
	userRepo := repository.NewUserRepository(pool)
	sessionRepo := repository.NewSessionRepository(redisCache)
	authSvc := service.NewAuthService(userRepo, sessionRepo, googleRepo)
	authHdlr := handler.NewAuthHandler(authSvc, cfg.PublicBaseURL, cfg.CookieSecure)

	r := gin.New()
	r.Use(
		gin.Recovery(),
		otelgin.Middleware(serviceName, otelgin.WithFilter(func(req *http.Request) bool {
			return req.URL.Path != "/health"
		})),
		gin.LoggerWithFormatter(accessLog),
		cors.New(corsConfig),
	)
	r.GET("/health", handler.Health)

	v1 := r.Group("/v1")
	v1.Use(middleware.RequireAllowedOrigin(cfg.AllowedOrigins), middleware.LoadUser(authSvc))
	{
		v1.GET("/auth/:provider", authHdlr.Login)
		v1.GET("/auth/:provider/callback", authHdlr.Callback)
		v1.POST("/auth/logout", authHdlr.Logout)
		v1.GET("/me", middleware.RequireUser, authHdlr.Me)

		v1.GET("/quicksearch", quicksearchHdlr.Quicksearch)
		v1.GET("/location", locationHdlr.List)
		v1.GET("/location/:id", locationHdlr.GetByID)
		v1.GET("/search/cafes", cafeHdlr.Search)
		v1.GET("/search/cafes/markers", cafeHdlr.Markers)
		v1.GET("/cafe/random", cafeHdlr.Random)
		v1.GET("/cafe/:id", cafeHdlr.GetByID)
		v1.GET("/cafe/:id/reviews", reviewHdlr.List)
		v1.GET("/cafe/:id/reviews/summary", reviewHdlr.Summary)
		v1.GET("/cafe/:id/reviews/mine", middleware.RequireUser, reviewHdlr.GetMine)
		v1.POST("/cafe/:id/reviews/mine", middleware.RequireUser, reviewHdlr.CreateMine)
		v1.PUT("/cafe/:id/reviews/mine", middleware.RequireUser, reviewHdlr.UpdateMine)
		v1.DELETE("/cafe/:id/reviews/mine", middleware.RequireUser, reviewHdlr.DeleteMine)
		v1.GET("/cafe/:id/feed", cafeHdlr.GetFeed)
		v1.GET("/filters", filterHdlr.Get)
		v1.GET("/sitemap", sitemapHdlr.Get)
	}

	// Graceful shutdown: on SIGTERM (a rollout or node drain) stop accepting
	// connections and let in-flight requests finish, then return so the defers
	// above close redis and the db pool and flush pending spans. The drain
	// timeout fits inside the pod's 30s grace period after its 5s preStop sleep.
	srv := &http.Server{Addr: ":" + cfg.AppPort, Handler: r}
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("starting server on :%s", cfg.AppPort)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	case <-sigCtx.Done():
		stopSignals() // a second signal kills the process right away
		log.Println("shutting down: draining in-flight requests")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("shutdown: %v", err)
		}
		log.Println("server stopped")
	}
}
