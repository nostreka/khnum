package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

var errSignalReplay = errors.New("signal already recorded")

func signalHandler(tokens map[string]string, now func() time.Time, record func(context.Context, string, time.Time, bool) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/signals/v1/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		token := tokens[id]
		auth := r.Header.Values("Authorization")
		if token == "" || len(auth) != 1 || !tokenEqual(auth[0], "Bearer "+token) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSONError(w, http.StatusUnauthorized, "signal token required")
			return
		}

		measuredAt, success, ok := decodeSignal(http.MaxBytesReader(w, r.Body, 4096))
		if !ok || measuredAt.After(now()) {
			writeJSONError(w, http.StatusBadRequest, "invalid signal")
			return
		}
		err := record(r.Context(), id, measuredAt.UTC(), success)
		switch {
		case errors.Is(err, errSignalReplay):
			writeJSONError(w, http.StatusConflict, "signal already recorded")
		case err != nil:
			writeJSONError(w, http.StatusInternalServerError, "could not record signal")
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	return mux
}

// Read exactly two keys so duplicate and case-insensitive matches cannot
// silently override a value as they would when decoding into a struct.
func decodeSignal(body io.Reader) (time.Time, bool, bool) {
	d := json.NewDecoder(body)
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return time.Time{}, false, false
	}
	var measuredAt time.Time
	var success *bool
	for range 2 {
		key, err := d.Token()
		if err != nil {
			return time.Time{}, false, false
		}
		switch key {
		case "measured_at":
			err = d.Decode(&measuredAt)
		case "success":
			err = d.Decode(&success)
		default:
			return time.Time{}, false, false
		}
		if err != nil {
			return time.Time{}, false, false
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || measuredAt.IsZero() || success == nil {
		return time.Time{}, false, false
	}
	if _, err := d.Token(); err != io.EOF {
		return time.Time{}, false, false
	}
	return measuredAt, *success, true
}
