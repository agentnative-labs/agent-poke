package main

import (
	"testing"
	"time"
)

func TestZoneDatabaseResolvesTheComposeZone(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Istanbul")
	if err != nil {
		t.Fatal(err)
	}
	if _, offset := time.Date(2026, 12, 1, 12, 0, 0, 0, zone).Zone(); offset != 3*60*60 {
		t.Fatalf("offset %d s, want +03:00", offset)
	}
}
