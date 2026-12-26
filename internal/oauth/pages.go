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
	Tools     map[string][]string
}

//go:embed consent.html
var consentHTML string

var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{"label": toolLabel}).Parse(consentHTML))

var toolLabels = map[string]string{
	"handoff":         "Send work and content to an internal agent",
	"notify_owner":    "Send you notifications through Huginn",
	"read_project":    "Read shared project notes",
	"project_status":  "Read project summaries",
	"memory_list":     "List shared notes",
	"memory_read":     "Read shared notes",
	"memory_search":   "Search shared notes",
	"memory_create":   "Create notes",
	"memory_update":   "Edit existing notes",
	"memory_append":   "Add text to existing notes",
	"ask_agent":       "Ask an internal agent a question",
	"task_suggest":    "Suggest tasks",
	"task_list":       "List tasks",
	"schedule_create": "Create schedules",
	"agent_result":    "Read internal agents’ results",
}

func toolLabel(name string) string {
	if label := toolLabels[name]; label != "" {
		return label
	}
	return name
}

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
	tools := make(map[string][]string)
	if s.cfg.ToolNames != nil {
		for _, resident := range residents {
			tools[resident.ID] = s.cfg.ToolNames(resident.ID)
		}
	}
	s.page(w, status, pageData{
		Title: "Choose an identity", Error: errMsg, Request: req, CSRF: req.csrf,
		Name: name, Resident: r.PostForm.Get("resident"), Residents: residents, Tools: tools,
	})
}
