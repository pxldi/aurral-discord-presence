package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCoverHostServesOnlyStoredCovers(t *testing.T) {
	h := newCoverHost("https://covers.example.org/")
	u, err := h.Put("al-1", []byte("jpegdata"), "image/jpeg")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := h.Put("al-1", []byte("other"), "image/jpeg"); again != u {
		t.Fatalf("same cover got a second URL: %s, %s", u, again)
	}
	path := strings.TrimPrefix(u, "https://covers.example.org")

	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, path, 200},
		{http.MethodHead, path, 200},
		{http.MethodPost, path, 404},
		{http.MethodGet, "/c/00000000000000000000000000000000.jpg", 404},
		{http.MethodGet, "/c/../etc/passwd", 404},
		{http.MethodGet, "/", 404},
		{http.MethodGet, "/healthz", 404},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Body.String() != "jpegdata" || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("body %q type %q", rec.Body.String(), rec.Header().Get("Content-Type"))
	}
}

func TestCoverHostKeepsAtMostMax(t *testing.T) {
	h := newCoverHost("https://c")
	for i := 0; i < coverHostMax+50; i++ {
		if _, err := h.Put(strings.Repeat("k", i+1), []byte("x"), "image/jpeg"); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.byID) > coverHostMax {
		t.Fatalf("%d covers stored, max %d", len(h.byID), coverHostMax)
	}
}
