package main

import (
	"net/http"
	"os"
	"time"
)

func main() {
	port := os.Getenv("LINKDAVE_PORT")
	if port == "" {
		port = "8080"
	}

	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://localhost:" + port + "/health")
	if err != nil || resp.StatusCode != http.StatusNoContent {
		os.Exit(1)
	}
	defer resp.Body.Close()
}
