package api

import (
	"crypto/subtle"
	"database/sql"
	"net/http"
	"os"
	"strings"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"

	"github.com/bruno.lopes/calendar/backend/internal/api/handlers"
)

// Version is set at build time
var Version = "dev"

type Server struct {
	db     *sql.DB
	router *gin.Engine
}

// NewServer builds the HTTP server.
//
// Environment:
//   - AUTH_TOKEN: when set, every /api request (except health and version) needs
//     "Authorization: Bearer <token>". The web app asks for it once and remembers it.
//   - CORS_ORIGINS: comma-separated origins allowed to call the API from another site.
//     Empty (the default) allows only the app's own origin, which is how it is served.
func NewServer(db *sql.DB) *Server {
	s := &Server{db: db, router: gin.Default()}
	s.router.SetTrustedProxies([]string{"127.0.0.1", "::1"})

	if origins := strings.TrimSpace(os.Getenv("CORS_ORIGINS")); origins != "" {
		config := cors.DefaultConfig()
		for _, o := range strings.Split(origins, ",") {
			if o = strings.TrimSpace(o); o != "" {
				config.AllowOrigins = append(config.AllowOrigins, o)
			}
		}
		config.AllowMethods = []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"}
		config.AllowHeaders = []string{"Origin", "Content-Type", "Authorization"}
		s.router.Use(cors.New(config))
	}

	s.setupRoutes(strings.TrimSpace(os.Getenv("AUTH_TOKEN")))
	return s
}

func requireToken(token string) gin.HandlerFunc {
	want := []byte("Bearer " + token)
	return func(c *gin.Context) {
		got := []byte(c.GetHeader("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized", "auth_required": true})
			return
		}
		c.Next()
	}
}

func (s *Server) setupRoutes(token string) {
	h := handlers.NewHandler(s.db)

	public := s.router.Group("/api")
	public.GET("/health", func(c *gin.Context) {
		if err := s.db.Ping(); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "error"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	public.GET("/version", func(c *gin.Context) {
		version := Version
		if v := os.Getenv("APP_VERSION"); v != "" {
			version = v
		}
		c.JSON(http.StatusOK, gin.H{"version": version, "auth_required": token != ""})
	})

	api := s.router.Group("/api")
	if token != "" {
		api.Use(requireToken(token))
	}
	{
		api.GET("/auth/check", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

		// Calendar endpoints
		api.GET("/calendar/:year", h.GetCalendar)
		api.POST("/calendar/:year/optimize", h.OptimizeVacations)
		api.DELETE("/calendar/:year/optimized", h.ClearOptimizedVacations)
		api.GET("/calendar/:year/suggestions", h.GetVacationSuggestions)

		// Vacation days endpoints
		api.GET("/vacations/:year", h.GetVacations)
		api.POST("/vacations/:year", h.AddVacation)
		api.DELETE("/vacations/:year/:date", h.RemoveVacation)
		api.PUT("/vacations/:year/bulk", h.BulkUpdateVacations)

		// Holidays endpoints
		api.GET("/holidays/:year", h.GetHolidays)
		api.GET("/holidays/:year/status", h.GetHolidayStatus)
		api.GET("/holidays/status", h.GetAllHolidayStatuses)
		api.POST("/holidays/:year/refresh", h.RefreshHolidays)
		api.POST("/holidays/company/preview", h.PreviewCompanyCalendar)
		api.GET("/cities", h.GetAvailableCities)

		// Year config endpoints
		api.GET("/config/:year", h.GetYearConfig)
		api.PUT("/config/:year", h.UpdateYearConfig)
		api.POST("/config/:year/copy-from/:sourceYear", h.CopyYearConfig)

		// Settings endpoints
		api.GET("/settings", h.GetSettings)
		api.PUT("/settings", h.UpdateSettings)
		api.GET("/settings/:key", h.GetSetting)
		api.PUT("/settings/:key", h.UpdateSetting)

		// Chat endpoints
		api.POST("/chat/:year", h.Chat)
		api.GET("/chat/:year/history", h.GetChatHistory)
		api.DELETE("/chat/:year/history", h.ClearChatHistory)

		// AI models endpoint
		api.GET("/models", h.GetAvailableModels)

		// Presets
		api.GET("/presets/work-week", h.GetWorkWeekPresets)
		api.GET("/presets/strategies", h.GetOptimizationStrategies)
	}
}

// Handler exposes the router (used by tests).
func (s *Server) Handler() http.Handler { return s.router }

func (s *Server) Run(addr string) error {
	srv := &http.Server{Addr: addr, Handler: s.router, ReadHeaderTimeout: 10 * 1e9}
	return srv.ListenAndServe()
}
