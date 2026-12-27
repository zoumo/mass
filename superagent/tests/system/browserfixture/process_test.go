package browserfixture

import (
	"io"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestObserverBrowserFixture(t *testing.T) {
	if os.Getenv("SUPERAGENT_BROWSER_TEST") != "1" {
		t.Skip("explicit browser fixture only")
	}
	stop := fixtureStop(t)
	started := time.Now()
	f := corefixture.New(t)
	// Keep a fixed explicit local port only for the browser runner's isolated fixture.
	b, err := os.ReadFile(f.Config)
	if err != nil {
		t.Fatal(err)
	}
	port := os.Getenv("SUPERAGENT_BROWSER_PORT")
	if port == "" {
		port = "18793"
	}
	corefixture.WriteFile(t, f.Config, strings.Replace(string(b), "127.0.0.1:0", "127.0.0.1:"+port, 1))
	receiver, _ := corefixture.OTLPReceiver(t, "")
	p := startBrowserCore(t, f, corefixture.TraceTestEnv(receiver.URL)...)
	r := corefixture.TriggerInput("browser-one")
	r.Message.Content[0].Text.Text = "Browser original body <script>window.attack=true</script>\n" + strings.Repeat("Long original text ", 1500)
	receipt := corefixture.SubmitTriggerInput(t, p, f, r)
	for i := range 55 {
		r := corefixture.TriggerInput("browser-" + strconv.Itoa(i))
		r.Message.Content[0].Text.Text = "Browser row " + strconv.Itoa(i)
		corefixture.SubmitTriggerInput(t, p, f, r)
	}
	tieBrowserRouterRegistrations(t, f)
	t.Logf("observer browser fixture ready at %s message=%s pid=%d platform=%s/%s elapsed=%s",
		p.Endpoint, receipt.MessageID, os.Getpid(), runtime.GOOS, runtime.GOARCH, time.Since(started))
	<-stop
}

func startBrowserCore(t *testing.T, fixture *corefixture.Fixture, env ...string) *corefixture.Process {
	t.Helper()
	process := fixture.Start(env...)
	t.Logf("browser fixture listener %s", process.Endpoint)
	return process
}

func fixtureStop(t *testing.T) <-chan struct{} {
	t.Helper()
	signal.Ignore(syscall.SIGPIPE)
	ctx, cancel := signal.NotifyContext(t.Context(), syscall.SIGTERM, os.Interrupt)
	t.Cleanup(cancel)
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	return ctx.Done()
}
