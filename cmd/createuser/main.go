// Command createuser provisions a password-auth account.
//
// Usage:
//
//	DATABASE_URL=mysql://msg:msg@localhost:3306/msg \
//	  go run ./cmd/createuser \
//	    -email user@example.com \
//	    -name "Alice" \
//	    -password "s3cret"
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/emilhauk/msg/internal/model"
	"github.com/emilhauk/msg/internal/store"
)

const bcryptCost = 12

func main() {
	email := flag.String("email", "", "Email address (required)")
	name := flag.String("name", "", "Display name (required)")
	password := flag.String("password", "", "Password (required)")
	flag.Parse()

	if *email == "" || *name == "" || *password == "" {
		fmt.Fprintln(os.Stderr, "usage: createuser -email <email> -name <name> -password <password>")
		os.Exit(1)
	}

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		databaseURL = "mysql://msg:msg@localhost:3306/msg"
	}
	st, err := store.Open(databaseURL)
	if err != nil {
		log.Fatalf("connect to mariadb: %v", err)
	}
	defer st.Close()

	hash, err := bcrypt.GenerateFromPassword([]byte(*password), bcryptCost)
	if err != nil {
		log.Fatalf("hash password: %v", err)
	}

	ctx := context.Background()
	normalizedEmail := strings.ToLower(strings.TrimSpace(*email))
	user, err := st.CreateUser(ctx, model.User{Name: strings.TrimSpace(*name), Email: normalizedEmail})
	if errors.Is(err, store.ErrEmailTaken) {
		fmt.Fprintf(os.Stderr, "error: email %q is already registered\n", normalizedEmail)
		os.Exit(1)
	}
	if err != nil {
		log.Fatalf("create user: %v", err)
	}
	if err := st.SetUserPassword(ctx, user.ID, string(hash)); err != nil {
		log.Fatalf("set user password: %v", err)
	}

	fmt.Printf("created user %s (%s)\n", user.Name, user.ID)
}
