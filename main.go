package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/go-sql-driver/mysql"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
	"go.opentelemetry.io/otel/trace"
)

var (
	serviceName    = envOr("OTEL_SERVICE_NAME", "gin-demo")
	serviceVersion = envOr("APP_VERSION", "dev")

	// Prometheus（pull 侧，/metrics 暴露，ServiceMonitor 抓取）
	httpRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gin_demo_http_requests_total",
		Help: "Total HTTP requests handled by gin-demo.",
	}, []string{"method", "route", "status"})

	httpDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "gin_demo_http_request_duration_seconds",
		Help:    "HTTP request latency in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"method", "route"})

	// OTel（push 侧，OTLP metrics 发到 Prometheus OTLP 接收器）
	otelRequestCounter metric.Int64Counter
	otelRequestDur     metric.Float64Histogram
)

func init() {
	prometheus.MustRegister(httpRequests, httpDuration)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func otlpEndpoint() string {
	return strings.TrimRight(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "/")
}

func baseResource() *resource.Resource {
	return resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName(serviceName),
		semconv.ServiceVersion(serviceVersion),
	)
}

type telemetry struct {
	tracer *sdktrace.TracerProvider
	logger *sdklog.LoggerProvider
	meter  *sdkmetric.MeterProvider
	otlp   otellog.Logger
}

// setupTelemetry 按环境变量分别启用三种信号（未设置 endpoint 时对应信号自动 noop）：
//   - OTEL_EXPORTER_OTLP_ENDPOINT: trace + log + metric 的公共 base URL（本 demo 指向 Jaeger :4318，同时 Loki 也有 /otlp 入口）
//   - OTEL_EXPORTER_OTLP_LOGS_ENDPOINT: 日志专用 URL（如 http://loki.observability.svc:3100/otlp/v1/logs）
//   - OTEL_EXPORTER_OTLP_METRICS_ENDPOINT: 指标专用 URL（如 http://prometheus...:9090/api/v1/otlp/v1/metrics）
func setupTelemetry(ctx context.Context) (*telemetry, error) {
	t := &telemetry{}
	base := otlpEndpoint()

	if base != "" {
		// --- traces ---
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, fmt.Errorf("otlp trace exporter: %w", err)
		}
		t.tracer = sdktrace.NewTracerProvider(
			sdktrace.WithBatcher(exp),
			sdktrace.WithResource(baseResource()),
		)
		otel.SetTracerProvider(t.tracer)
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		))
	}

	// --- logs（OTLP）---
	if logsEndpoint := os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"); logsEndpoint != "" {
		exp, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(logsEndpoint))
		if err != nil {
			return nil, fmt.Errorf("otlp log exporter: %w", err)
		}
		t.logger = sdklog.NewLoggerProvider(
			sdklog.WithResource(baseResource()),
			sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)),
		)
		otel.SetLoggerProvider(t.logger)
		t.otlp = otel.GetLoggerProvider().Logger("gin-demo/access")
	}

	// --- metrics（OTLP push）---
	if metricsEndpoint := os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"); metricsEndpoint != "" {
		exp, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(metricsEndpoint))
		if err != nil {
			return nil, fmt.Errorf("otlp metric exporter: %w", err)
		}
		interval, _ := time.ParseDuration(envOr("OTEL_METRIC_EXPORT_INTERVAL", "10s"))
		reader := sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(interval))
		t.meter = sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(baseResource()),
			sdkmetric.WithReader(reader),
		)
		otel.SetMeterProvider(t.meter)
		m := otel.Meter("gin-demo/http")
		t.counterInit(m)
	}
	return t, nil
}

func (t *telemetry) counterInit(m metric.Meter) {
	var err error
	otelRequestCounter, err = m.Int64Counter("gin_demo_otlp_requests_total",
		metric.WithDescription("HTTP requests handled by gin-demo (OTLP push)"))
	if err != nil {
		log.Printf("otel counter init: %v", err)
	}
	otelRequestDur, err = m.Float64Histogram("gin_demo_otlp_request_duration_seconds",
		metric.WithDescription("HTTP request latency in seconds (OTLP push)"),
		metric.WithUnit("s"))
	if err != nil {
		log.Printf("otel histogram init: %v", err)
	}
}

func (t *telemetry) shutdown(ctx context.Context) {
	if t.tracer != nil {
		_ = t.tracer.Shutdown(ctx)
	}
	if t.logger != nil {
		_ = t.logger.Shutdown(ctx)
	}
	if t.meter != nil {
		_ = t.meter.Shutdown(ctx)
	}
}

func (t *telemetry) emitLog(ctx context.Context, msg string, attrs ...attribute.KeyValue) {
	if t.otlp == nil {
		return
	}
	var r otellog.Record
	r.SetTimestamp(time.Now())
	r.SetSeverity(otellog.SeverityInfo)
	r.SetSeverityText("INFO")
	r.SetBody(attribute.StringValue(msg))
	for _, a := range attrs {
		r.AddAttributes(a)
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttributes(
			attribute.String("trace_id", sc.TraceID().String()),
			attribute.String("span_id", sc.SpanID().String()),
		)
	}
	t.otlp.Emit(ctx, r)
}

func tracingMiddleware(t *telemetry) gin.HandlerFunc {
	tracer := otel.Tracer("gin-demo/http")
	return func(c *gin.Context) {
		ctx := otel.GetTextMapPropagator().Extract(c.Request.Context(), propagation.HeaderCarrier(c.Request.Header))
		route := c.FullPath()
		if route == "" {
			route = "unknown"
		}
		ctx, span := tracer.Start(ctx, c.Request.Method+" "+route,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				semconv.HTTPRequestMethodKey.String(c.Request.Method),
				semconv.HTTPRoute(route),
				semconv.URLPath(c.Request.URL.Path),
				semconv.ServerAddress(c.Request.Host),
			),
		)
		c.Request = c.Request.WithContext(ctx)

		start := time.Now()
		c.Next()

		status := c.Writer.Status()
		elapsed := time.Since(start)
		statusStr := strconv.Itoa(status)
		// pull 侧（Prometheus ServiceMonitor）
		httpRequests.WithLabelValues(c.Request.Method, route, statusStr).Inc()
		httpDuration.WithLabelValues(c.Request.Method, route).Observe(elapsed.Seconds())
		// push 侧（OTLP）
		if otelRequestCounter != nil {
			attrs := metric.WithAttributes(
				attribute.String("method", c.Request.Method),
				attribute.String("route", route),
				attribute.String("status", statusStr),
			)
			otelRequestCounter.Add(ctx, 1, attrs)
			otelRequestDur.Record(ctx, elapsed.Seconds(), metric.WithAttributes(
				attribute.String("method", c.Request.Method),
				attribute.String("route", route),
			))
		}
		span.SetAttributes(semconv.HTTPResponseStatusCode(status))
		span.End()

		msg := fmt.Sprintf("request method=%s route=%s status=%d duration=%s",
			c.Request.Method, route, status, elapsed)
		// stdout（Promtail → Loki）
		log.Printf("%s trace_id=%s", msg, span.SpanContext().TraceID())
		// OTLP（Loki /otlp 入口或任意 OTLP 后端）
		t.emitLog(ctx, msg,
			attribute.String("method", c.Request.Method),
			attribute.String("route", route),
			attribute.Int("status", status),
		)
	}
}

// dbMiddleware 把数据库状态作为依赖注入到 context，供 handler 使用。
func dbMiddleware(db *sql.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		if db != nil {
			c.Set("db", db)
		}
		c.Next()
	}
}

func setupDB(ctx context.Context) (*sql.DB, error) {
	dsn := os.Getenv("DATABASE_DSN")
	if dsn == "" {
		return nil, nil
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(3 * time.Minute)

	// 启动时探测一次；失败不退出（保持服务可启动，/healthz 会如实报告 db 状态）
	if err := db.PingContext(ctx); err != nil {
		log.Printf("db ping failed: %v", err)
	} else {
		log.Printf("db connected")
	}
	return db, nil
}

func main() {
	ctx := context.Background()
	tel, err := setupTelemetry(ctx)
	if err != nil {
		log.Fatalf("setup telemetry: %v", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tel.shutdown(shutdownCtx)
	}()

	db, err := setupDB(ctx)
	if err != nil {
		log.Printf("setup db: %v", err)
	}
	if db != nil {
		defer db.Close()
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery(), tracingMiddleware(tel), dbMiddleware(db))

	r.GET("/healthz", func(c *gin.Context) {
		dbStatus := "disabled"
		if d, ok := c.Get("db"); ok && d != nil {
			dbStatus = "ok"
			if err := d.(*sql.DB).PingContext(c.Request.Context()); err != nil {
				dbStatus = "error: " + err.Error()
				tel.emitLog(c.Request.Context(), "db ping failed: "+err.Error(), attribute.String("component", "database"))
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "service": serviceName, "version": serviceVersion, "db": dbStatus})
	})

	r.GET("/hello/:name", func(c *gin.Context) {
		name := c.Param("name")
		span := trace.SpanFromContext(c.Request.Context())
		span.SetAttributes(attribute.String("demo.name", name))
		time.Sleep(30 * time.Millisecond)
		c.JSON(http.StatusOK, gin.H{
			"message":  fmt.Sprintf("hello, %s!", name),
			"trace_id": span.SpanContext().TraceID().String(),
		})
	})

	// 往 MySQL 写一行访问记录再读回，验证数据库读写打通
	r.POST("/visits/:name", func(c *gin.Context) {
		d, ok := c.Get("db")
		if !ok || d == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database not configured"})
			return
		}
		db := d.(*sql.DB)
		ctx := c.Request.Context()
		_, err := db.ExecContext(ctx,
			"INSERT INTO visits (name, note) VALUES (?, ?)", c.Param("name"), c.Query("note"))
		if err != nil {
			log.Printf("db insert failed: %v", err)
			tel.emitLog(ctx, "db insert failed: "+err.Error(),
				attribute.String("component", "database"), attribute.String("op", "insert"))
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusCreated, gin.H{"status": "inserted", "name": c.Param("name")})
	})

	r.GET("/visits", func(c *gin.Context) {
		d, ok := c.Get("db")
		if !ok || d == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database not configured"})
			return
		}
		db := d.(*sql.DB)
		rows, err := db.QueryContext(c.Request.Context(),
			"SELECT id, name, COALESCE(note,''), created_at FROM visits ORDER BY id DESC LIMIT 20")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		defer rows.Close()
		type visit struct {
			ID        int64  `json:"id"`
			Name      string `json:"name"`
			Note      string `json:"note"`
			CreatedAt string `json:"created_at"`
		}
		out := make([]visit, 0, 20)
		for rows.Next() {
			var v visit
			var ts time.Time
			if err := rows.Scan(&v.ID, &v.Name, &v.Note, &ts); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			v.CreatedAt = ts.Format(time.RFC3339)
			out = append(out, v)
		}
		c.JSON(http.StatusOK, gin.H{"visits": out, "count": len(out)})
	})

	r.GET("/metrics", gin.WrapH(promhttp.Handler()))

	port := envOr("PORT", "8080")
	srv := &http.Server{Addr: ":" + port, Handler: r}

	go func() {
		log.Printf("%s %s listening on :%s", serviceName, serviceVersion, port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
