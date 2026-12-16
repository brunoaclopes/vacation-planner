package main

import (
	"log"
	"os"

	"github.com/bruno.lopes/calendar/backend/internal/api"
	"github.com/bruno.lopes/calendar/backend/internal/database"
	"github.com/bruno.lopes/calendar/backend/internal/holidays"
)

func main() {
	dbPath := os.Getenv("DB_PATH")
	if dbPath == "" {
		dbPath = "./data/calendar.db"
	}
	db, err := database.Initialize(dbPath)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	defer db.Close()

	holidays.SetDB(db)
	var calendarificKey string
	db.QueryRow(`SELECT value FROM settings WHERE key = 'calendarific_api_key'`).Scan(&calendarificKey)
	if calendarificKey != "" {
		holidays.SetCalendarificAPIKey(calendarificKey)
		log.Println("Calendarific API key loaded from settings")
	}
	var companyURL, companyMode string
	db.QueryRow(`SELECT value FROM settings WHERE key = 'company_calendar_url'`).Scan(&companyURL)
	db.QueryRow(`SELECT value FROM settings WHERE key = 'company_calendar_mode'`).Scan(&companyMode)
	holidays.SetCompanyCalendar(companyURL, companyMode)
	if companyURL != "" {
		log.Printf("Company holiday calendar configured (mode %s)", companyMode)
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if os.Getenv("AUTH_TOKEN") != "" {
		log.Println("API access token required (AUTH_TOKEN is set)")
	}

	server := api.NewServer(db)
	log.Printf("Starting server on port %s", port)
	if err := server.Run(":" + port); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}
