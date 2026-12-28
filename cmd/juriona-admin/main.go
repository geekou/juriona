package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"juriona/internal/config"
	"juriona/internal/security"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	email := flag.String("email", "", "administrator email")
	displayName := flag.String("display-name", "律师", "lawyer display name")
	password := flag.String("password", "", "administrator password; at least 10 characters")
	flag.Parse()
	if strings.TrimSpace(*email) == "" || *password == "" {
		log.Fatal("-email and -password are required")
	}
	hash, ok := security.HashPassword(*password)
	if !ok {
		log.Fatal("password must contain at least 10 characters")
	}
	databaseURL, err := config.ResolveDatabaseURL(os.Getenv("JURIONA_DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if err := db.PingContext(context.Background()); err != nil {
		log.Fatal(err)
	}
	var id string
	err = db.QueryRowContext(context.Background(), `
		INSERT INTO users(email,display_name,password_hash,role,status,is_admin)
		VALUES($1,$2,$3,'lawyer','active',true)
		RETURNING id`, strings.TrimSpace(*email), strings.TrimSpace(*displayName), hash).Scan(&id)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("created lawyer with system management permission: %s (%s)\n", *email, id)
}
