package server

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"
)

// statusAuthorized lets in an agent token, either as a Bearer token (API
// clients) or as the Basic auth password (browsers, any user name).
func (s *Server) statusAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if s.authorized(r) {
		return true
	}
	if _, password, ok := r.BasicAuth(); ok && s.validToken(password) {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="Tritunnel", charset="UTF-8"`)
	writePage(w, http.StatusUnauthorized, "Token required", "Enter an agent token as the password (any user name).")
	return false
}

func (s *Server) tunnels() []TunnelInfo {
	return s.manager.list(func(subdomain string) string {
		_, address := s.tunnelURL(subdomain)
		return address
	})
}

func (s *Server) statusJSON(w http.ResponseWriter, r *http.Request) {
	if !s.statusAuthorized(w, r) {
		return
	}
	agents, _ := s.manager.counts()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Agents  int          `json:"agents"`
		Tunnels []TunnelInfo `json:"tunnels"`
	}{agents, s.tunnels()})
}

func (s *Server) statusPage(w http.ResponseWriter, r *http.Request) {
	if !s.statusAuthorized(w, r) {
		return
	}
	agents, _ := s.manager.counts()
	tunnels := s.tunnels()
	var rows strings.Builder
	for _, t := range tunnels {
		lock := ""
		if t.Protected {
			lock = "🔒"
		}
		last := "—"
		if t.LastRequest != nil {
			last = ago(*t.LastRequest)
		}
		agent := t.AgentID
		if len(agent) > 8 {
			agent = agent[:8]
		}
		fmt.Fprintf(&rows, `<tr><td><a href="%[1]s">%[2]s</a></td><td class="c">%[3]s</td><td><code>%[4]s</code></td><td class="n">%[5]d</td><td>%[6]s</td><td>%[7]s</td><td><code>%[8]s</code></td></tr>`,
			html.EscapeString(t.URL), html.EscapeString(t.Subdomain), lock, html.EscapeString(t.Target), t.Requests, last, ago(t.CreatedAt), html.EscapeString(agent))
	}
	if len(tunnels) == 0 {
		rows.WriteString(`<tr><td colspan="7" class="empty">No tunnel is open.</td></tr>`)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="30"><title>Tritunnel · %[1]s</title>
<style>body{font-family:system-ui,sans-serif;max-width:64rem;margin:3rem auto;padding:0 1rem;color:#222}h1{font-size:1.4rem}p{color:#555}
table{border-collapse:collapse;width:100%%;font-size:.95rem}th,td{text-align:left;padding:.45rem .6rem;border-bottom:1px solid #e4e4e4}
th{font-weight:600;color:#555}td.n{text-align:right;font-variant-numeric:tabular-nums}td.c{text-align:center}.empty{color:#777;text-align:center;padding:2rem}code{font-size:.85rem}</style>
</head><body><h1>Tritunnel · %[1]s</h1><p>%[2]d agent(s) connected, %[3]d tunnel(s) open. Refreshes every 30 s.</p>
<table><thead><tr><th>Site</th><th title="Password protected">Lock</th><th>Agent target</th><th>Requests</th><th>Last visit</th><th>Opened</th><th>Agent</th></tr></thead><tbody>%[4]s</tbody></table>
</body></html>`, html.EscapeString(s.domain), agents, len(tunnels), rows.String())
}

// ago formats how long ago t was, coarsely.
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}
