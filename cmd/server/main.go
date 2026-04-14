package main

import (
	"log"

	"pickup-platform/internal/app"
)

func main() {
	if err := app.Run(); err != nil {
		log.Fatalf("startup failed: %v", err)
	}
}
