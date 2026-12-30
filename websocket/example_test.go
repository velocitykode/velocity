package websocket_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/sse"
	_ "go.vel.build/velocity/sse/memory"
	"go.vel.build/velocity/websocket"
)

// A test dials a handler in memory: httpclient.NewTest hands it the
// request, and the connection stays inside the process. The handler here is
// a websocket hub.
func ExampleDial() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Serve a hub on GET /ws, which anyone may join.
	app, err := velocity.New(ctx, struct{ LogLevel, SSEDriver string }{"error", "memory"})
	if err != nil {
		panic(err)
	}
	defer app.Close()

	hub, err := sse.Open(ctx, app)
	if err != nil {
		panic(err)
	}
	defer hub.Close()

	ws, err := websocket.Open(ctx, app, hub)
	if err != nil {
		panic(err)
	}
	defer ws.Close()

	app.Web.Handle("GET /ws", ws.Handler(websocket.Socket{
		Join: func(*http.Request, string) error { return nil },
	}))

	// Dial it, in a program with the client from httpclient.New.
	client, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, app.Web)
	if err != nil {
		panic(err)
	}

	conn, err := websocket.Dial(ctx, client, "wss://chat.example.com/ws", websocket.DialConfig{
		Header: http.Header{"Authorization": {"Bearer token"}},
	})
	if err != nil {
		panic(err)
	}
	defer conn.Close(websocket.CloseNormal, "")

	// Send a message and read the answer.
	if err := conn.Write(ctx, websocket.Text, []byte(`{"type":"join","channel":"news"}`)); err != nil {
		panic(err)
	}

	_, p, err := conn.Read(ctx)
	fmt.Println(string(p), err)

	// A close from the server comes back from Read with its code.
	cancel()
	conn2, err := websocket.Dial(context.Background(), client, "wss://chat.example.com/ws", websocket.DialConfig{})
	if err != nil {
		panic(err)
	}
	defer conn2.Close(websocket.CloseNormal, "")

	_, _, err = conn2.Read(context.Background())
	if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
		fmt.Println(ce.Code)
	}
	// Output:
	// {"type":"joined","channel":"news"} <nil>
	// 1001
}
