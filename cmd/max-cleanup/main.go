// Command max-cleanup previews or deactivates one unused MAX ghost on Synapse.
// It runs separately so the bridge does not need a Synapse admin token.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	_ "github.com/lib/pq"
	"github.com/papaklim/mautrix-max/internal/cleanup"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	server := flag.String("server", "", "Synapse admin origin (HTTPS or loopback)")
	domain := flag.String("domain", "", "Matrix server name")
	service := flag.String("appservice", "max", "MAX application service ID")
	target := flag.String("deactivate", "", "exact MXID from a preview (default: preview only)")
	room := flag.String("room", "", "exact former group room ID from the same preview")
	flag.Parse()
	if flag.NArg() != 0 || (*target == "") != (*room == "") {
		return errors.New("use either preview mode or both -deactivate and -room")
	}
	s, err := cleanup.NewSynapse(*server, *domain, *service, os.Getenv("SYNAPSE_ADMIN_TOKEN"))
	if err != nil {
		return err
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL must reference the bridge PostgreSQL database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return errors.New("cannot open bridge database")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("cannot start bridge database transaction")
	}
	defer tx.Rollback()
	if *target != "" {
		// Run offline. Refuse concurrent use of the dedicated bridge DB and
		// keep references stable through the final Synapse checks.
		if _, err = tx.ExecContext(ctx, "LOCK TABLE users, portals, max_ghost_refs IN SHARE MODE NOWAIT"); err != nil {
			return err
		}
		var busy bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND pid<>pg_backend_pid() AND backend_type='client backend')`).Scan(&busy)
		if err != nil {
			return err
		}
		if busy {
			return errors.New("bridge database in use; stop the bridge and close other clients first")
		}
	}
	candidates, err := cleanup.Candidates(ctx, tx)
	if err != nil {
		return err
	}
	if *target != "" {
		if err := s.Deactivate(ctx, candidates, *target, *room); err != nil {
			return err
		}
		fmt.Println("Deactivated", *target)
		return nil
	}
	if err := tx.Rollback(); err != nil {
		return err
	}
	count := 0
	for _, c := range candidates {
		ok, err := s.Eligible(ctx, c)
		if err != nil {
			return err
		}
		if ok {
			fmt.Printf("%s\t%s\n", s.MXID(c), c.Room)
			count++
		}
	}
	fmt.Printf("Preview only. %d eligible. No accounts changed.\n", count)
	return nil
}
