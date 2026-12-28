package velocity_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	velocity "go.vel.build/velocity"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/ratelimit"
	ratememory "go.vel.build/velocity/ratelimit/memory"
	_ "go.vel.build/velocity/session/cookie"
	_ "go.vel.build/velocity/storage/local"
	"go.vel.build/velocity/web"
)

// main loads the config and New starts the core services from it; Close stops
// them at shutdown.
func ExampleNew() {
	// appConfig stands for the app's whole config.
	type appConfig struct {
		Name      string `env:"APP_NAME" default:"shop"`
		LogFormat string `env:"APP_LOG_STYLE" default:"json"`

		AppKey config.Secret `env:"APP_KEY"`

		CacheDriver   string `env:"CACHE_DRIVER"`
		StorageDriver string `env:"STORAGE_DRIVER"`
		SessionDriver string `env:"SESSION_DRIVER"`
	}

	// The environment as a server would have it; APP_KEY is from crypt.NewKey.
	environ := []string{"APP_NAME=market", "APP_KEY=" + crypt.NewKey(), "CACHE_DRIVER=memory", "STORAGE_DRIVER=local", "SESSION_DRIVER=cookie"}
	cfg, err := config.Parse[appConfig](environ)
	if err != nil {
		fmt.Println(err)
		return
	}

	app, err := velocity.New(context.Background(), cfg)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer app.Close()

	fmt.Println(cfg.Name)
}

// An app reads its asset manifest only when it serves, so ./app -h works
// before the assets are built. Serve runs the setup just before it listens;
// its error stops Listen.
func ExampleApp_OnServe() {
	cfg := struct {
		AppKey                                    config.Secret
		CacheDriver, StorageDriver, SessionDriver string
	}{config.NewSecret(crypt.NewKey()), "memory", "local", "cookie"}
	app, err := velocity.New(context.Background(), cfg)
	if err != nil {
		fmt.Println(err)
		return
	}

	app.OnServe(func(ctx context.Context) error {
		fmt.Println("reading public/build/meta.json")
		return errors.New("page: no public/build/meta.json")
	})

	fmt.Println(app.Listen(context.Background()))
	// Output:
	// reading public/build/meta.json
	// page: no public/build/meta.json
}

// An app closes its own resources, such as a second database pool, with
// OnClose, so they close before the logger and their errors come back from
// Close.
func ExampleApp_OnClose() {
	cfg := struct {
		AppKey                                    config.Secret
		CacheDriver, StorageDriver, SessionDriver string
	}{config.NewSecret(crypt.NewKey()), "memory", "local", "cookie"}
	app, err := velocity.New(context.Background(), cfg)
	if err != nil {
		fmt.Println(err)
		return
	}

	app.OnClose(func() error {
		fmt.Println("closing the reports pool")
		return nil
	})

	fmt.Println(app.Close())
	// Output:
	// closing the reports pool
	// <nil>
}

// An app adds its commands, usually a list kept in its commands package.
// Run runs the one the program's arguments name, then closes the app;
// with none it serves.
func ExampleApp_Commands() {
	cfg := struct {
		AppKey                                    config.Secret
		CacheDriver, StorageDriver, SessionDriver string
	}{config.NewSecret(crypt.NewKey()), "memory", "local", "cookie"}
	app, err := velocity.New(context.Background(), cfg)
	if err != nil {
		fmt.Println(err)
		return
	}

	// report sales prints the sales of the last --days days.
	sales := velocity.Command{
		Name:  "sales",
		Group: "report",
		Help:  "Print the sales report.",
		Flags: []velocity.Flag{{Name: "days", Help: "how many days back", Value: true, Default: "7"}},
		Run: func(ctx context.Context, app *velocity.App, in velocity.Input) error {
			fmt.Printf("sales of the last %s days\n", in.String("days"))
			return nil
		},
	}

	app.Commands(sales)

	// The program's arguments, as the shell would give them.
	os.Args = []string{"/srv/shop", "report", "sales", "--days", "30"}
	fmt.Println(app.Run(context.Background()))
	// Output:
	// sales of the last 30 days
	// <nil>
}

// A value a core service cannot use stops boot.
func ExampleNew_error() {
	// appConfig stands for the app's whole config.
	type appConfig struct {
		Name      string `env:"APP_NAME" default:"shop"`
		LogFormat string `env:"APP_LOG_STYLE" default:"json"`

		CacheDriver   string `env:"CACHE_DRIVER"`
		StorageDriver string `env:"STORAGE_DRIVER"`
		SessionDriver string `env:"SESSION_DRIVER"`
	}

	_, err := velocity.New(context.Background(), appConfig{LogFormat: "xml", CacheDriver: "memory", StorageDriver: "local", SessionDriver: "cookie"})
	fmt.Println(err)
	// Output:
	// config: APP_LOG_STYLE="xml": invalid value: log: Format="xml" is not json or text
	// config: field AppKey: required key not set: set APP_KEY; sessions are sealed with it
}

// An app limits its /api group to 100 requests a second per client, with
// bursts of 200, and its login to 5 tries a minute. Behind a proxy, key by
// ratelimit.TrustProxies instead of ClientIP.
func Example_rateLimit() {
	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)

	// Make the limiters on one store; each keeps its keys under its name.
	store, _ := ratememory.New(100_000)
	lim, _ := ratelimit.New(ratelimit.Config{Name: "api", Rate: 100, Per: time.Second, Burst: 200}, store)
	loginLim, _ := ratelimit.New(ratelimit.Config{Name: "login", Rate: 5, Per: time.Minute, Burst: 5}, store)

	// Limit the group, and the login route on top of it.
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		panic(err)
	}

	api := r.Group("/api", web.Limit(lim, ratelimit.ClientIP))
	doLogin := func(w http.ResponseWriter, req *http.Request) error { return web.JSON(w, "welcome") }
	api.Handle("POST /login", doLogin, web.Limit(loginLim, ratelimit.ClientIP))

	// The sixth login in a minute gets 429 with Retry-After. A server
	// would run web.Serve on ":4000".
	for i := range 6 {
		req := httptest.NewRequest("POST", "/api/login", nil)
		req.Header.Set(web.RequestIDHeader, "r1")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		// Show the last two answers.
		if i >= 4 {
			fmt.Print(w.Code, " Retry-After=", w.Header().Get("Retry-After"), " ", w.Body)
		}
	}

	// Output:
	// 200 Retry-After= "welcome"
	// 429 Retry-After=12 {"type":"about:blank","title":"Too Many Requests","status":429,"class":"too many requests","request_id":"r1"}
}
