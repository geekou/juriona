package main

import (
	"database/sql"
	"flag"
	"log"
	"os"

	"juriona/internal/config"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func main() {
	direction := flag.String("command", "up", "migration command: up, down, status")
	flag.Parse()
	dsn := os.Getenv("JURIONA_DATABASE_URL")
	dsn, err := config.ResolveDatabaseURL(dsn)
	if err != nil {
		log.Fatal(err)
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		log.Fatal(err)
	}
	if err := goose.SetDialect("postgres"); err != nil {
		log.Fatal(err)
	}

	switch *direction {
	case "up":
		err = goose.Up(db, "db/migrations")
	case "down":
		err = goose.Down(db, "db/migrations")
	case "status":
		err = goose.Status(db, "db/migrations")
	default:
		log.Fatalf("unknown migration command %q", *direction)
	}
	if err != nil {
		log.Fatal(err)
	}
}
