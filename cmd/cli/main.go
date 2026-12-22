package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"

	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/migrations"
)

func usage() {
	fmt.Fprintln(os.Stderr, "usage: superade <version|migrate up|down|ls> [-url DSN]")
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("superade dev (P1a skeleton)")
	case "migrate":
		fs := flag.NewFlagSet("migrate", flag.ExitOnError)
		url := fs.String("url", os.Getenv("SUPERADE_DATABASE_URL"), "database DSN")
		_ = fs.Parse(os.Args[2:])
		sub := fs.Arg(0)
		switch sub {
		case "ls":
			files, err := store.Files(migrations.Dir(), ".")
			if err != nil {
				fatal(err)
			}
			for _, f := range files {
				fmt.Println(f)
			}
		case "up", "down":
			if *url == "" {
				fatal(fmt.Errorf("SUPERADE_DATABASE_URL or -url required"))
			}
			db, err := sql.Open("postgres", *url) // driver 由 MISON-4 以 pgx 注册；无 driver 时此处清晰报错
			if err != nil {
				fatal(err)
			}
			defer db.Close()
			if err := store.Migrate(context.Background(), db, migrations.Dir(), ".", sub == "up"); err != nil {
				fatal(err)
			}
			fmt.Println("migrate", sub, "ok")
		default:
			usage()
			os.Exit(2)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
