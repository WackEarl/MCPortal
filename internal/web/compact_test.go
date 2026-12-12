package web

import (
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// On narrow screens the servers page shows one compact card per server; the
// cells that are "-" there are marked so that the stylesheet can hide them.
func TestServersPageMarksUnknownValuesForNarrowScreens(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	now := e.clk.Now()
	e.setServers([]ServerStatus{
		{Name: "alpha", Kind: "stdio", Status: "up", Since: now.Add(-2 * time.Minute), MemoryBytes: new(int64(10 << 20)), CPUPercent: new(1.5), Tools: 3, ToolsKnown: true},
		{Name: "beta", Kind: "http", Status: "down", Error: "transport failure: handshake failed"},
	})
	_, body := e.get("/servers")
	for _, want := range []string{
		`<td class="srv-name" data-label="Server"><strong>alpha</strong></td>`,
		`<td class="srv-status" data-label="Status">`,
		`<td class="num srv-uptime" data-label="Uptime"`,
		`<td class="num srv-memory" data-label="Memory">10.0 MiB</td>`,
		`<td class="num srv-cpu" data-label="CPU">1.5 %</td>`,
		`<td class="num srv-tools" data-label="Tools">3</td>`,
		`<td class="srv-error none" data-label="Last error">`,
		`<td class="num srv-uptime none" data-label="Uptime">-</td>`,
		`<td class="num srv-memory none" data-label="Memory">-</td>`,
		`<td class="num srv-cpu none" data-label="CPU">-</td>`,
		`<td class="num srv-tools none" data-label="Tools">-</td>`,
		`<td class="srv-error server-error" data-label="Last error">transport failure: handshake failed</td>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("servers page lacks %q", want)
		}
	}
	// The order of the servers is kept.
	if strings.Index(body, "<strong>alpha</strong>") > strings.Index(body, "<strong>beta</strong>") {
		t.Error("servers are not in the given order")
	}
}

func TestAuditLogMarksEmptyCellsForNarrowScreens(t *testing.T) {
	e := newEnv(t, true)
	if err := e.st.Audit(t.Context(), store.AuditEntry{Actor: "operator", Event: "login_ok", Detail: "ip=192.0.2.1"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Audit(t.Context(), store.AuditEntry{Actor: "demo", Event: "request_created", Bot: "demo", Server: "files", Tool: "list_notes"}); err != nil {
		t.Fatal(err)
	}
	e.mustLogin()
	_, body := e.get("/unlock/audit")
	for _, want := range []string{
		`<td class="audit-bot none" data-label="Bot"></td>`,
		`<td class="audit-server none" data-label="Server"></td>`,
		`<td class="audit-tool none" data-label="Tool"></td>`,
		`<td class="muted audit-detail none" data-label="Detail"></td>`,
		`<td class="audit-bot" data-label="Bot">demo</td>`,
		`<td class="muted audit-detail" data-label="Detail">ip=192.0.2.1</td>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("audit page lacks %q", want)
		}
	}
}

// The narrow layout hides the cells marked none and lays the rows out as
// cards; the wide layout keeps the table.
func TestStylesheetHasCompactNarrowLayout(t *testing.T) {
	_, css := newEnv(t, true).get("/static/style.css")
	for _, want := range []string{
		"table.stack td:empty, table.stack td.none { display: none; }",
		"table.servers tbody { display: grid;",
		"table.servers td.srv-status { order: 1; margin-left: auto; }",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css lacks %q", want)
		}
	}
}
