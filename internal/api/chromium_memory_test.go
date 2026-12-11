package api

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
	webassets "github.com/local/new-agent/web"
)

func TestChromiumMemoryMigrationHistory(t *testing.T) {
	if os.Getenv("NEW_AGENT_RUN_BROWSER_TEST") != "1" {
		t.Skip("set NEW_AGENT_RUN_BROWSER_TEST=1 with built frontend assets")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := filepath.Join(dir, "workspace")
	runner, err := tools.NewRunner(st, workspace, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		AppName: "memory-browser-fixture", DataDir: dir, WorkspaceDir: workspace,
		MaxAgentTurns: 1, MaxHeavyTools: 1,
		PairingCode: "memory-browser-pair", AuthSecret: "memory-browser-session-secret-at-least-32",
	}
	rt := runtime.New(cfg, st, runner)
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	if _, err := st.EnsureSession(ctx, "browser-session", "Browser Session"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 23; i++ {
		mem, err := st.CreateMemory(ctx, store.CreateMemoryInput{
			Category: "preference", Scope: "quarantine:legacy:browser", Key: fmt.Sprintf("page_key_%02d", i),
			Content: fmt.Sprintf("Historical browse fixture %02d", i), Source: "legacy",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.MigrateQuarantinedMemory(ctx, mem.ID, "browser-session"); err != nil {
			t.Fatal(err)
		}
	}
	assets, err := webassets.DistFS()
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(cfg, st, rt, assets)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	if executable := os.Getenv("NEW_AGENT_CHROME_PATH"); executable != "" {
		opts = append(opts, chromedp.ExecPath(executable))
	}
	browserAllocator, stopAllocator := chromedp.NewExecAllocator(ctx, opts...)
	defer stopAllocator()
	browser, stopBrowser := chromedp.NewContext(browserAllocator)
	defer stopBrowser()

	click := func(prefix string) {
		t.Helper()
		query := fmt.Sprintf(`(() => {
			const button = Array.from(document.querySelectorAll('button')).find(
				b => !b.disabled && b.textContent.trim().startsWith(%q));
			if (!button) return false;
			button.click();
			return true;
		})()`, prefix)
		if _, err := chromedp.Run(browser, chromedp.Poll[bool](query)); err != nil {
			t.Fatalf("click %q: %v", prefix, err)
		}
	}
	hasText := func(want string) {
		t.Helper()
		expression := fmt.Sprintf("document.body.innerText.includes(%q)", want)
		if _, err := chromedp.Run(browser, chromedp.Poll[bool](expression)); err != nil {
			t.Fatalf("wait for %q: %v", want, err)
		}
	}
	bodyText := func() string {
		t.Helper()
		text, err := chromedp.Run(browser, chromedp.Text("body"))
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	if err := chromedp.Do(browser, chromedp.Navigate(httpServer.URL),
		chromedp.WaitVisible("#pairing-code"), chromedp.SendKeys("#pairing-code", cfg.PairingCode)); err != nil {
		t.Fatal(err)
	}
	click("Connect")
	click("Memories")
	click("Review isolated legacy memories")
	hasText("Legacy Migration History (23)")
	hasText("Historical browse fixture 23")
	first := bodyText()
	click("Older migrations")
	hasText("Historical browse fixture 01")
	second := bodyText()
	click("Newer migrations")
	hasText("Historical browse fixture 23")
	back := bodyText()

	if strings.Contains(first, "Historical browse fixture 01") ||
		strings.Contains(second, "Historical browse fixture 23") ||
		strings.Contains(back, "Historical browse fixture 01") {
		t.Fatal("migration history pages showed records from the wrong page")
	}
}
