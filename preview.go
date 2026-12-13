package mailkit

import (
	"bytes"
	"encoding/json"
	"html/template"
	"net/http"
	"strings"

	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

// IsPreviewAllowed strictly evaluates whether the /_mail preview inbox routes
// may be mounted or served in env.
//
// Production hard-block: ALWAYS returns false when env is config.Production or
// case-insensitively matches "production" / "prod", even if PreviewEnabled is
// explicitly set to true.
//
// In non-production environments, respects explicit PreviewEnabled when non-nil,
// and otherwise defaults to true only for local, testing, dev, and development.
func IsPreviewAllowed(cfg Config, env config.Environment) bool {
	if isProductionEnv(env) {
		return false
	}
	if cfg.PreviewEnabled != nil {
		return *cfg.PreviewEnabled
	}
	switch strings.ToLower(strings.TrimSpace(string(env))) {
	case string(config.Local), string(config.Testing), "dev", "development":
		return true
	default:
		return false
	}
}

func isProductionEnv(env config.Environment) bool {
	if env == config.Production {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(string(env))) {
	case "production", "prod":
		return true
	default:
		return false
	}
}

func (p *Package) mountPreviewRoutes(route *routing.Router, cfg *config.Config) {
	if !IsPreviewAllowed(p.cfg, cfg.App.Env) {
		return
	}
	prefix, err := p.cfg.NormalizedPreviewPath()
	if err != nil {
		prefix = DefaultPreviewPath
	}

	route.Get(prefix, p.handleInboxIndex).Name("mailkit.preview.index")
	route.Get(prefix+"/api/messages", p.handleListMessages).Name("mailkit.preview.api.list")
	route.Delete(prefix+"/api/messages", p.handleClearMessages).Name("mailkit.preview.api.clear_delete")
	route.Get(prefix+"/api/messages/{id}", p.handleGetMessageJSON).Name("mailkit.preview.api.show")
	route.Delete(prefix+"/api/messages/{id}", p.handleDeleteMessage).Name("mailkit.preview.api.delete")
	route.Post(prefix+"/api/clear", p.handleClearMessages).Name("mailkit.preview.api.clear")
	route.Post(prefix+"/clear", p.handleClearMessages).Name("mailkit.preview.clear")
	route.Get(prefix+"/{id}", p.handlePreviewHTML).Name("mailkit.preview.html")
	route.Get(prefix+"/{id}/text", p.handlePreviewText).Name("mailkit.preview.text")
}

func (p *Package) guardPreview(r *web.Request) *web.Response {
	appCfg := config.From(r)
	if !IsPreviewAllowed(p.cfg, appCfg.App.Env) {
		return web.Abort(http.StatusNotFound)
	}
	return nil
}

func withNoStore(res *web.Response) *web.Response {
	res.Header.Set("Cache-Control", "private, no-store")
	res.Header.Set("X-Content-Type-Options", "nosniff")
	return res
}

// handleInboxIndex serves GET /_mail.
func (p *Package) handleInboxIndex(r *web.Request) *web.Response {
	if denied := p.guardPreview(r); denied != nil {
		return denied
	}
	prefix, err := p.cfg.NormalizedPreviewPath()
	if err != nil {
		prefix = DefaultPreviewPath
	}
	html := RenderInboxHTML(prefix, p.inbox.List())
	res := withNoStore(web.HTML(html))
	res.Header.Set("X-Frame-Options", "SAMEORIGIN")
	return res
}

// handlePreviewHTML serves GET /_mail/{id} as an HTML email preview.
func (p *Package) handlePreviewHTML(r *web.Request) *web.Response {
	if denied := p.guardPreview(r); denied != nil {
		return denied
	}
	id := r.PathValue("id")
	msg, ok := p.inbox.Get(id)
	if !ok {
		return web.Abort(http.StatusNotFound)
	}
	body := msg.HTML
	if strings.TrimSpace(body) == "" {
		body = renderPlainTextFallbackHTML(msg)
	}
	res := withNoStore(web.HTML(body))
	res.Header.Set("X-Frame-Options", "SAMEORIGIN")
	res.Header.Set("Content-Security-Policy", "sandbox")
	return res
}

// handlePreviewText serves GET /_mail/{id}/text as plain text.
func (p *Package) handlePreviewText(r *web.Request) *web.Response {
	if denied := p.guardPreview(r); denied != nil {
		return denied
	}
	id := r.PathValue("id")
	msg, ok := p.inbox.Get(id)
	if !ok {
		return web.Abort(http.StatusNotFound)
	}
	return withNoStore(web.Text(msg.Text))
}

// handleListMessages serves GET /_mail/api/messages.
func (p *Package) handleListMessages(r *web.Request) *web.Response {
	if denied := p.guardPreview(r); denied != nil {
		return denied
	}
	messages := p.inbox.List()
	return withNoStore(web.JSON(map[string]any{
		"count":    len(messages),
		"messages": messages,
	}))
}

// handleGetMessageJSON serves GET /_mail/api/messages/{id}.
func (p *Package) handleGetMessageJSON(r *web.Request) *web.Response {
	if denied := p.guardPreview(r); denied != nil {
		return denied
	}
	msg, ok := p.inbox.Get(r.PathValue("id"))
	if !ok {
		return web.Abort(http.StatusNotFound)
	}
	return withNoStore(web.JSON(msg))
}

// handleClearMessages serves POST /_mail/clear, POST /_mail/api/clear, and DELETE /_mail/api/messages.
func (p *Package) handleClearMessages(r *web.Request) *web.Response {
	if denied := p.guardPreview(r); denied != nil {
		return denied
	}
	cleared := p.inbox.Clear()
	return withNoStore(web.JSON(map[string]any{
		"cleared": cleared,
	}))
}

// handleDeleteMessage serves DELETE /_mail/api/messages/{id}.
func (p *Package) handleDeleteMessage(r *web.Request) *web.Response {
	if denied := p.guardPreview(r); denied != nil {
		return denied
	}
	id := r.PathValue("id")
	if !p.inbox.Delete(id) {
		return web.Abort(http.StatusNotFound)
	}
	return withNoStore(web.JSON(map[string]any{
		"deleted": true,
		"id":      id,
	}))
}

type inboxViewData struct {
	BasePath     string
	BasePathJSON template.JS
	Count        int
	Messages     []inboxItemView
	First        *inboxDetailView
}

type inboxItemView struct {
	ID      string
	Subject string
	To      string
	Active  bool
}

type inboxDetailView struct {
	ID      string
	Subject string
	From    string
	To      string
	CC      string
	BCC     string
	HasHTML bool
	HTML    string
	Text    string
	Headers []HeaderPair
}

var plainFallbackTmpl = template.Must(template.New("plain_fallback").Parse(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>{{.Subject}}</title></head>
<body style="margin:0;padding:24px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;white-space:pre-wrap;color:#111827;background:#ffffff;">{{.Text}}</body>
</html>`))

func renderPlainTextFallbackHTML(msg CapturedMessage) string {
	var buf bytes.Buffer
	_ = plainFallbackTmpl.Execute(&buf, msg)
	return buf.String()
}

var inboxHTMLTmpl = template.Must(template.New("mailkit_inbox").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Mail Preview ({{.Count}})</title>
  <style>
    :root { color-scheme: light dark; --bg: #f8fafc; --surface: #ffffff; --border: #e2e8f0; --text: #0f172a; --muted: #64748b; --accent: #111827; --hover: #f1f5f9; --danger: #dc2626; }
    @media (prefers-color-scheme: dark) {
      :root { --bg: #0b0f19; --surface: #111827; --border: #1f2937; --text: #f8fafc; --muted: #94a3b8; --accent: #f8fafc; --hover: #1e293b; --danger: #ef4444; }
    }
    * { box-sizing: border-box; }
    body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif; background: var(--bg); color: var(--text); height: 100vh; display: flex; flex-direction: column; }
    header { display: flex; align-items: center; justify-content: space-between; padding: 12px 16px; background: var(--surface); border-bottom: 1px solid var(--border); gap: 12px; }
    .brand { display: flex; align-items: center; gap: 10px; font-weight: 700; font-size: 15px; }
    .badge { display: inline-block; padding: 2px 8px; border-radius: 999px; font-size: 12px; background: var(--hover); color: var(--muted); border: 1px solid var(--border); }
    .actions { display: flex; gap: 8px; }
    .btn { border: 1px solid var(--border); background: var(--surface); color: var(--text); padding: 6px 12px; border-radius: 6px; font-size: 13px; font-weight: 500; cursor: pointer; text-decoration: none; }
    .btn:hover { background: var(--hover); }
    .btn-danger { color: var(--danger); }
    main { flex: 1; display: grid; grid-template-columns: 320px 1fr; min-height: 0; }
    @media (max-width: 768px) { main { grid-template-columns: 1fr; } }
    aside { background: var(--surface); border-right: 1px solid var(--border); overflow-y: auto; display: flex; flex-direction: column; }
    .msg-item { width: 100%; text-align: left; background: transparent; border: 0; border-bottom: 1px solid var(--border); padding: 12px 14px; cursor: pointer; color: var(--text); }
    .msg-item:hover, .msg-item.active { background: var(--hover); }
    .msg-subject { font-weight: 600; font-size: 14px; margin-bottom: 4px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
    .msg-meta { font-size: 12px; color: var(--muted); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
    .empty-list, .empty-detail { padding: 28px; color: var(--muted); font-size: 14px; }
    section.detail { display: flex; flex-direction: column; min-height: 0; background: var(--bg); }
    .detail-head { background: var(--surface); border-bottom: 1px solid var(--border); padding: 16px 20px 0; }
    .detail-title-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
    .detail-title-row h2 { margin: 0 0 8px; font-size: 18px; }
    .detail-meta { font-size: 13px; color: var(--muted); display: grid; gap: 4px; margin-bottom: 12px; }
    .lbl { font-weight: 600; color: var(--text); }
    .tabs { display: flex; gap: 4px; }
    .tab { border: 0; border-bottom: 2px solid transparent; background: transparent; color: var(--muted); padding: 8px 12px; font-size: 13px; font-weight: 600; cursor: pointer; }
    .tab.active { color: var(--text); border-bottom-color: var(--accent); }
    .detail-body { flex: 1; min-height: 0; display: flex; flex-direction: column; }
    .preview-frame { flex: 1; width: 100%; border: 0; background: #ffffff; }
    .preview-text { flex: 1; margin: 0; padding: 20px; overflow: auto; white-space: pre-wrap; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 13px; line-height: 1.5; }
    .preview-headers { flex: 1; padding: 20px; overflow: auto; }
    .meta-table { width: 100%; border-collapse: collapse; background: var(--surface); border: 1px solid var(--border); }
    .meta-table th, .meta-table td { text-align: left; padding: 8px 12px; border-bottom: 1px solid var(--border); font-size: 13px; vertical-align: top; }
    .meta-table th { width: 220px; color: var(--muted); font-weight: 600; }
    .error-banner { padding: 10px 16px; background: #fef2f2; color: #991b1b; border-bottom: 1px solid #fecaca; font-size: 13px; display: flex; align-items: center; justify-content: space-between; gap: 12px; }
    @media (prefers-color-scheme: dark) {
      .error-banner { background: #450a0a; color: #fecaca; border-bottom-color: #7f1d1d; }
    }
    .hidden { display: none !important; }
  </style>
</head>
<body data-preview-base="{{.BasePath}}">
  <header>
    <div class="brand">
      <span>Local Mail Preview</span>
      <span class="badge" id="msg-count">{{.Count}}</span>
    </div>
    <div class="actions">
      <button type="button" class="btn" id="btn-refresh">Refresh</button>
      <button type="button" class="btn btn-danger" id="btn-clear">Clear All</button>
    </div>
  </header>
  <div id="error-banner" class="error-banner hidden" role="alert"></div>
  <main>
    <aside id="msg-list">
      {{- if not .Messages}}
      <div class="empty-list">No emails captured yet. Send an email using <code>MAIL_MAILER=preview</code> and refresh.</div>
      {{- else}}
      {{- range .Messages}}
      <button type="button" class="msg-item{{if .Active}} active{{end}}" data-id="{{.ID}}">
        <div class="msg-subject">{{.Subject}}</div>
        <div class="msg-meta">{{.To}}</div>
      </button>
      {{- end}}
      {{- end}}
    </aside>
    <section class="detail" id="detail-pane">
      {{- if .First}}
      <div class="detail-head">
        <div class="detail-title-row">
          <h2 id="detail-subject">{{.First.Subject}}</h2>
          <div class="actions">
            <a class="btn" href="{{$.BasePath}}/{{.First.ID}}" target="_blank" rel="noopener">Raw HTML</a>
            <a class="btn" href="{{$.BasePath}}/{{.First.ID}}/text" target="_blank" rel="noopener">Raw Text</a>
            <button type="button" id="btn-delete" class="btn btn-danger" data-id="{{.First.ID}}">Delete</button>
          </div>
        </div>
        <div class="detail-meta" id="detail-meta">
          <div><span class="lbl">From:</span> {{.First.From}}</div>
          <div><span class="lbl">To:</span> {{.First.To}}</div>
          {{- if .First.CC}}<div><span class="lbl">CC:</span> {{.First.CC}}</div>{{end}}
          {{- if .First.BCC}}<div><span class="lbl">BCC:</span> {{.First.BCC}}</div>{{end}}
        </div>
        <div class="tabs">
          <button type="button" class="tab active" data-tab="html">HTML</button>
          <button type="button" class="tab" data-tab="text">Plain Text</button>
          <button type="button" class="tab" data-tab="headers">Headers &amp; Metadata</button>
        </div>
      </div>
      <div class="detail-body">
        <iframe id="preview-frame" class="preview-frame{{if not .First.HasHTML}} hidden{{end}}" sandbox="" srcdoc="{{.First.HTML}}" title="Email HTML Preview"></iframe>
        <pre id="preview-text" class="preview-text{{if .First.HasHTML}} hidden{{end}}">{{.First.Text}}</pre>
        <div id="preview-headers" class="preview-headers hidden">
          <table class="meta-table"><tbody>
            {{- if .First.Headers}}
              {{- range .First.Headers}}<tr><th>{{.Name}}</th><td>{{.Value}}</td></tr>{{end}}
            {{- else}}
              <tr><td colspan="2">No custom headers.</td></tr>
            {{- end}}
          </tbody></table>
        </div>
      </div>
      {{- else}}
      <div class="empty-detail">Select an email from the inbox to preview it.</div>
      {{- end}}
    </section>
  </main>
  <script>
    (function () {
      const API_BASE = {{.BasePathJSON}};
      let messages = [];
      let selectedId = null;
      let activeTab = "html";
      const listEl = document.getElementById("msg-list");
      const detailEl = document.getElementById("detail-pane");
      const countEl = document.getElementById("msg-count");
      const errorEl = document.getElementById("error-banner");
      function el(tag, className, text) {
        const node = document.createElement(tag);
        if (className) node.className = className;
        if (text !== undefined && text !== null) node.textContent = String(text);
        return node;
      }
      function showError(message) {
        errorEl.textContent = String(message);
        errorEl.classList.remove("hidden");
      }
      function clearError() {
        errorEl.textContent = "";
        errorEl.classList.add("hidden");
      }
      async function requestJSON(url, options) {
        let res;
        try {
          res = await fetch(url, options);
        } catch (err) {
          throw new Error("Network request failed: " + (err && err.message ? err.message : String(err)));
        }
        if (!res.ok) {
          throw new Error("Request failed with HTTP " + res.status);
        }
        try {
          return await res.json();
        } catch (err) {
          throw new Error("Invalid JSON response: " + (err && err.message ? err.message : String(err)));
        }
      }
      function renderList() {
        countEl.textContent = String(messages.length);
        document.title = "Mail Preview (" + messages.length + ")";
        listEl.replaceChildren();
        if (messages.length === 0) {
          listEl.appendChild(el("div", "empty-list", "No emails captured yet."));
          return;
        }
        for (const msg of messages) {
          const btn = el("button", "msg-item" + (msg.id === selectedId ? " active" : ""));
          btn.type = "button";
          btn.dataset.id = msg.id;
          btn.appendChild(el("div", "msg-subject", msg.subject || "(no subject)"));
          btn.appendChild(el("div", "msg-meta", (msg.to || []).join(", ")));
          btn.addEventListener("click", () => { selectedId = msg.id; renderList(); renderDetail(msg); });
          listEl.appendChild(btn);
        }
      }
      function renderDetail(msg) {
        detailEl.replaceChildren();
        if (!msg) { detailEl.appendChild(el("div", "empty-detail", "Select an email from the inbox to preview it.")); return; }
        const head = el("div", "detail-head");
        const titleRow = el("div", "detail-title-row");
        titleRow.appendChild(el("h2", "", msg.subject || "(no subject)"));
        const actions = el("div", "actions");
        const encodedId = encodeURIComponent(msg.id);
        const rawHTML = el("a", "btn", "Raw HTML");
        rawHTML.href = API_BASE + "/" + encodedId;
        rawHTML.target = "_blank";
        rawHTML.rel = "noopener";
        actions.appendChild(rawHTML);
        const rawText = el("a", "btn", "Raw Text");
        rawText.href = API_BASE + "/" + encodedId + "/text";
        rawText.target = "_blank";
        rawText.rel = "noopener";
        actions.appendChild(rawText);
        const delBtn = el("button", "btn btn-danger", "Delete");
        delBtn.type = "button";
        delBtn.id = "btn-delete";
        delBtn.dataset.id = msg.id;
        delBtn.addEventListener("click", async () => {
          try {
            await requestJSON(API_BASE + "/api/messages/" + encodeURIComponent(msg.id), {
              method: "DELETE",
              headers: { "Accept": "application/json" }
            });
            clearError();
            await loadMessages();
          } catch (err) {
            showError("Failed to delete message: " + err.message);
          }
        });
        actions.appendChild(delBtn);
        titleRow.appendChild(actions);
        head.appendChild(titleRow);
        const meta = el("div", "detail-meta");
        for (const [k, v] of [["ID", msg.id], ["From", msg.from], ["To", (msg.to || []).join(", ")], ["CC", (msg.cc || []).join(", ")], ["BCC", (msg.bcc || []).join(", ")]]) {
          if (!v) continue;
          const row = el("div");
          row.appendChild(el("span", "lbl", k + ": "));
          row.appendChild(document.createTextNode(v));
          meta.appendChild(row);
        }
        head.appendChild(meta);
        if (activeTab === "html" && !msg.html) activeTab = "text";
        const tabs = el("div", "tabs");
        for (const [key, label] of [["html", "HTML"], ["text", "Plain Text"], ["headers", "Headers & Metadata"]]) {
          const tab = el("button", "tab" + (activeTab === key ? " active" : ""), label);
          tab.type = "button";
          tab.addEventListener("click", () => { activeTab = key; renderDetail(msg); });
          tabs.appendChild(tab);
        }
        head.appendChild(tabs);
        detailEl.appendChild(head);
        const body = el("div", "detail-body");
        if (activeTab === "html") {
          if (msg.html) {
            const frame = el("iframe", "preview-frame");
            frame.setAttribute("sandbox", "");
            frame.setAttribute("title", "Email HTML Preview");
            frame.setAttribute("srcdoc", msg.html);
            body.appendChild(frame);
          } else {
            body.appendChild(el("div", "empty-detail", "This email has no HTML body."));
          }
        } else if (activeTab === "text") {
          body.appendChild(el("pre", "preview-text", msg.text || "(no plain-text body)"));
        } else {
          const wrap = el("div", "preview-headers");
          const table = el("table", "meta-table");
          const tbody = el("tbody");
          const addRow = (k, v) => { const tr = el("tr"); tr.appendChild(el("th", "", k)); tr.appendChild(el("td", "", v)); tbody.appendChild(tr); };
          addRow("Message ID", msg.id);
          addRow("Received At (Unix)", String(msg.receivedAt));
          for (const h of (msg.headers || [])) addRow("Header: " + h.name, h.value);
          for (const t of (msg.tags || [])) addRow("Tag: " + t.name, t.value);
          for (const a of (msg.attachments || [])) addRow("Attachment", a.fileName + " (" + a.mimeType + ")");
          table.appendChild(tbody);
          wrap.appendChild(table);
          body.appendChild(wrap);
        }
        detailEl.appendChild(body);
      }
      async function loadMessages() {
        try {
          const data = await requestJSON(API_BASE + "/api/messages", { headers: { "Accept": "application/json" } });
          clearError();
          messages = Array.isArray(data && data.messages) ? data.messages : [];
          if (!messages.some((m) => m.id === selectedId)) selectedId = messages.length ? messages[0].id : null;
          renderList();
          renderDetail(messages.find((m) => m.id === selectedId) || null);
        } catch (err) {
          showError("Failed to load messages: " + err.message);
        }
      }
      document.getElementById("btn-refresh").addEventListener("click", loadMessages);
      document.getElementById("btn-clear").addEventListener("click", async () => {
        try {
          await requestJSON(API_BASE + "/clear", {
            method: "POST",
            headers: { "Accept": "application/json" }
          });
          clearError();
          selectedId = null;
          await loadMessages();
        } catch (err) {
          showError("Failed to clear messages: " + err.message);
        }
      });
      loadMessages();
    })();
  </script>
</body>
</html>`))

// RenderInboxHTML renders the self-contained /_mail HTML preview UI with
// strictly escaped messages and a sandboxed HTML preview iframe.
func RenderInboxHTML(basePath string, messages []CapturedMessage) string {
	rawJSON, _ := json.Marshal(basePath)
	safeJSON := strings.ReplaceAll(string(rawJSON), "</", `<\/`)

	items := make([]inboxItemView, len(messages))
	for i, m := range messages {
		subj := m.Subject
		if subj == "" {
			subj = "(no subject)"
		}
		items[i] = inboxItemView{
			ID:      m.ID,
			Subject: subj,
			To:      strings.Join(m.To, ", "),
			Active:  i == 0,
		}
	}

	var first *inboxDetailView
	if len(messages) > 0 {
		m := messages[0]
		subj := m.Subject
		if subj == "" {
			subj = "(no subject)"
		}
		text := m.Text
		if text == "" {
			text = "(no plain-text body)"
		}
		first = &inboxDetailView{
			ID:      m.ID,
			Subject: subj,
			From:    m.From,
			To:      strings.Join(m.To, ", "),
			CC:      strings.Join(m.CC, ", "),
			BCC:     strings.Join(m.BCC, ", "),
			HasHTML: strings.TrimSpace(m.HTML) != "",
			HTML:    m.HTML,
			Text:    text,
			Headers: m.Headers,
		}
	}

	var buf bytes.Buffer
	_ = inboxHTMLTmpl.Execute(&buf, inboxViewData{
		BasePath:     basePath,
		BasePathJSON: template.JS(safeJSON),
		Count:        len(messages),
		Messages:     items,
		First:        first,
	})
	return buf.String()
}
