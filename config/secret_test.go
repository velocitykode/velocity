package config_test

import (
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"os"

	"go.vel.build/velocity/config"
)

// A Secret prints [secret] for every fmt verb, also inside a struct;
// string(s) gives the value.
func ExampleSecret_Format() {
	cfg, _ := config.Parse[appConfig]([]string{"MAIL_FROM=a@b.c", "MAIL_PASSWORD=hunter2"})
	fmt.Printf("%v %s %d %+v\n", cfg.Mail.Password, cfg.Mail.Password, cfg.Mail.Password, cfg.Mail)
	fmt.Println(string(cfg.Mail.Password))
	// Output:
	// [secret] [secret] [secret] {From:a@b.c Password:[secret] Port:587 TimeoutSeconds:10}
	// hunter2
}

// A Secret writes [secret] through encoding/json and log/slog.
func ExampleSecret_MarshalText() {
	cfg, _ := config.Parse[appConfig]([]string{"MAIL_FROM=a@b.c", "MAIL_PASSWORD=hunter2"})
	j, _ := json.Marshal(cfg.Mail)
	fmt.Println(string(j))
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	log.Info("mail", "password", cfg.Mail.Password)
	// Output:
	// {"From":"a@b.c","Password":"[secret]","Port":587,"TimeoutSeconds":10}
	// level=INFO msg=mail password=[secret]
}
