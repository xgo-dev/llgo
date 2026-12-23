package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
)

const buildRev = 1

type healthResp struct {
	OK   bool   `json:"ok"`
	Path string `json:"path"`
	Rev  int    `json:"rev"`
}

type panicResp struct {
	OK        bool   `json:"ok"`
	Recovered string `json:"recovered"`
	Rev       int    `json:"rev"`
}

func withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				raw, _ := json.Marshal(panicResp{OK: false, Recovered: fmt.Sprint(rec), Rev: buildRev})
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write(raw)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := json.Marshal(healthResp{OK: true, Path: r.URL.Path, Rev: buildRev})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("/panic", func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})

	h := withRecover(mux)

	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/health", nil))
	fmt.Println(w1.Code, w1.Body.String())

	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/panic", nil))
	fmt.Println(w2.Code, w2.Body.String())
}
