package ws_test

// Godoc examples for the ws package. Compiled and run by go test.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/lee8oi/soshell/ws"
)

// ExampleUpgrade shows a minimal echo server: upgrade the HTTP request
// and echo data messages back until the peer closes.
func ExampleUpgrade() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(mt, data); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	// srv.URL is http://127.0.0.1:port — ClientDial accepts http:// too.
	c, err := ws.ClientDial(srv.URL+"/ws", 5*time.Second)
	if err != nil {
		fmt.Println("dial:", err)
		return
	}
	defer c.Close()

	if err := ws.ClientSendMessage(c, "ping"); err != nil {
		fmt.Println("send:", err)
		return
	}
	_, data, err := c.ReadMessage()
	if err != nil {
		fmt.Println("read:", err)
		return
	}
	fmt.Println(string(data))
	// Output: ping
}

// ExampleClientDial rounds a message trip against an echo server,
// demonstrating the client side on its own.
func ExampleClientDial() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r, ws.MaxMessage(64<<10))
		if err != nil {
			return
		}
		defer conn.Close()
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if err := conn.WriteMessage(mt, append([]byte("echo: "), data...)); err != nil {
			return
		}
	}))
	defer srv.Close()

	c, err := ws.ClientDial(srv.URL+"/echo", 5*time.Second)
	if err != nil {
		fmt.Println("dial:", err)
		return
	}
	defer c.Close()

	if err := ws.ClientSendMessage(c, "hello"); err != nil {
		fmt.Println("send:", err)
		return
	}
	_, data, err := c.ReadMessage()
	if err != nil {
		fmt.Println("read:", err)
		return
	}
	fmt.Println(string(data))
	// Output: echo: hello
}
