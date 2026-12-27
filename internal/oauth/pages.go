package oauth

import (
	_ "embed"
	"html/template"
	"net/http"

	"github.com/progamesigner/heimdall/internal/hub"
)

type pageData struct {
	Title     string
	Error     string
	Name      string
	Resident  string
	Waiting   bool
	Request   *Request
	CSRF      string
	Residents []hub.Resident
}

//go:embed consent.html
var consentHTML string

var pageTemplate = template.Must(template.New("page").Parse(consentHTML))

func (s *Server) page(w http.ResponseWriter, status int, d pageData) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	if err := pageTemplate.Execute(w, d); err != nil {
		s.log.Error("render page", "err", err)
	}
}

func (s *Server) consentPage(w http.ResponseWriter, r *http.Request, status int, req *Request, errMsg string) {
	name := req.ClientName
	if r.PostForm.Has("name") {
		name = r.PostForm.Get("name")
	}
	residents := s.hub.Residents()
	s.page(w, status, pageData{
		Title: "Choose an identity", Error: errMsg, Request: req, CSRF: req.csrf,
		Name: name, Resident: r.PostForm.Get("resident"), Residents: residents,
	})
}
