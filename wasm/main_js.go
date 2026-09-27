// Command catdropwasm is catdrop's browser client: the js/wasm build that gives the
// web app a byte stream to a sender over a tailcat tunnel.
//
// It exists rather than reusing tailcat's own web entrypoint because catdrop's
// HELLO carries the client's own public key, so the sender can lock its
// allowlist to it at the transport level. tailcat's
// tailcatDial returns only the connection, never the identity behind it.
//
// The framing on top of this stream lives in the web app, in TypeScript. The
// stream is raw bytes: there is no HTTP client here, and none is needed.
//
// The browser is relay-only. The wasm build has no UDP and no WebRTC, so it
// cannot hole punch, and every byte crosses the relay twice. It still
// receives the native peer's advertised endpoints, which is why the threat
// model says a recipient learns the sender's IP even in a browser.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"syscall/js"
	"time"

	"github.com/kirillleventcov/catdrop/internal/transport"
)

// dialTimeout bounds bringing the tunnel up, including handshake retries.
const dialTimeout = 60 * time.Second

func main() {
	js.Global().Set("catdropNewIdentity", js.FuncOf(catdropNewIdentity))
	js.Global().Set("catdropDial", js.FuncOf(catdropDial))
	if f := js.Global().Get("onCatdropReady"); f.Type() == js.TypeFunction {
		f.Invoke()
	}
	select {}
}

// catdropNewIdentity returns a fresh persistent client identity:
//
//	{ privateKey: string, publicKey: string }
//
// The app stores privateKey and reuses it on every load. That is not just
// convenience: once a sender has locked its allowlist to this client, a
// reconnect presenting a different key is dropped silently at the handshake,
// so a browser that regenerated its identity could never resume.
//
// publicKey is base64 of the raw 32 key bytes, which is what a HELLO frame
// carries.
func catdropNewIdentity(this js.Value, args []js.Value) any {
	id := transport.NewClientIdentity()
	priv, err := id.MarshalText()
	if err != nil {
		return rejectedPromise(err)
	}
	raw, err := id.PeerKey().Raw()
	if err != nil {
		return rejectedPromise(err)
	}
	return js.ValueOf(map[string]any{
		"privateKey": string(priv),
		"publicKey":  base64.StdEncoding.EncodeToString(raw),
	})
}

// catdropDial opens the single stream to a sender.
//
//	catdropDial({
//	  token: string,       // the sender's "tc..." token (required)
//	  port: number,        // TCP port inside the tunnel (required)
//	  privateKey: string,  // from catdropNewIdentity; ephemeral if empty
//	  verbose: bool,
//	})
//
// It resolves to a connection object:
//
//	{ publicKey, read() -> Promise<Uint8Array|null>, write(u8),
//	  closeWrite() -> Promise, close() -> Promise }
//
// One stream per call, and each call builds a whole client. Two concurrent
// clients sharing an identity would collide on the sender's peer map, which
// is keyed by node key, so the app must keep to one stream at a time and
// multiplex inside the framing.
func catdropDial(this js.Value, args []js.Value) any {
	if len(args) != 1 || args[0].Type() != js.TypeObject {
		return rejectedPromise(errors.New("catdropDial requires an options object"))
	}
	opts := args[0]
	token := optString(opts, "token")
	keyText := optString(opts, "privateKey")
	verbose := opts.Get("verbose").Truthy()
	port := 0
	if p := opts.Get("port"); p.Type() == js.TypeNumber {
		port = p.Int()
	}

	return makePromise(func() (any, error) {
		if token == "" {
			return nil, errors.New("token is required")
		}
		if port <= 0 || port > 65535 {
			return nil, fmt.Errorf("port %d is out of range", port)
		}

		var id *transport.ClientIdentity
		if keyText != "" {
			id = &transport.ClientIdentity{}
			if err := id.UnmarshalText([]byte(keyText)); err != nil {
				return nil, fmt.Errorf("parsing privateKey: %w", err)
			}
		}

		logf := func(string, ...any) {}
		if verbose {
			logf = log.Printf
		}
		cl, err := transport.NewClient(transport.ClientOptions{
			Token:    transport.Token(token),
			Identity: id,
			Verbose:  verbose,
			Logf:     logf,
			// No DERP map URL: catdrop's tokens always embed the relay region, so
			// a browser receiver never contacts Tailscale.
		})
		if err != nil {
			return nil, err
		}

		ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
		defer cancel()
		conn, err := cl.Dial(ctx, uint16(port))
		if err != nil {
			cl.Close()
			return nil, err
		}

		var pubB64 string
		if raw, err := cl.PeerKey().Raw(); err == nil {
			pubB64 = base64.StdEncoding.EncodeToString(raw)
		}
		return makeJSConn(conn, pubB64, func() { cl.Close() }), nil
	})
}

// makeJSConn wraps the tunneled stream as a JavaScript object.
//
// read is pull-based, which is what keeps a large transfer from filling
// browser memory: the page reads only when it is ready, and a fast sender
// stalls on TCP backpressure instead.
func makeJSConn(c net.Conn, publicKey string, onClose func()) js.Value {
	buf := make([]byte, 64<<10)
	return js.ValueOf(map[string]any{
		"publicKey": publicKey,
		"read": js.FuncOf(func(this js.Value, args []js.Value) any {
			return makePromise(func() (any, error) {
				n, err := c.Read(buf)
				if n > 0 {
					u8 := js.Global().Get("Uint8Array").New(n)
					js.CopyBytesToJS(u8, buf[:n])
					return u8, nil
				}
				if err == nil || errors.Is(err, io.EOF) {
					return js.Null(), nil
				}
				return nil, err
			})
		}),
		"write": js.FuncOf(func(this js.Value, args []js.Value) any {
			if len(args) != 1 {
				return rejectedPromise(errors.New("write requires a Uint8Array"))
			}
			b := make([]byte, args[0].Get("length").Int())
			js.CopyBytesToGo(b, args[0])
			return makePromise(func() (any, error) {
				if _, err := c.Write(b); err != nil {
					return nil, err
				}
				return js.Undefined(), nil
			})
		}),
		"closeWrite": js.FuncOf(func(this js.Value, args []js.Value) any {
			return makePromise(func() (any, error) {
				cw, ok := c.(interface{ CloseWrite() error })
				if !ok {
					return nil, errors.New("connection does not support half-close")
				}
				if err := cw.CloseWrite(); err != nil {
					return nil, err
				}
				return js.Undefined(), nil
			})
		}),
		// close resolves once the client engine is down. It is a promise
		// rather than a plain call because the transport keeps the engine
		// up briefly after the stream closes so the final ACK actually
		// leaves this process (see transport's closeFlush); blocking a JS
		// callback for that would stall the event loop the Go runtime
		// itself needs.
		"close": js.FuncOf(func(this js.Value, args []js.Value) any {
			return makePromise(func() (any, error) {
				c.Close()
				if onClose != nil {
					onClose()
				}
				return js.Undefined(), nil
			})
		}),
	})
}

func optString(v js.Value, name string) string {
	if p := v.Get(name); p.Type() == js.TypeString {
		return p.String()
	}
	return ""
}

func makePromise(f func() (any, error)) js.Value {
	handler := js.FuncOf(func(this js.Value, args []js.Value) any {
		resolve, reject := args[0], args[1]
		go func() {
			if res, err := f(); err == nil {
				resolve.Invoke(res)
			} else {
				reject.Invoke(js.Global().Get("Error").New(err.Error()))
			}
		}()
		return nil
	})
	return js.Global().Get("Promise").New(handler)
}

func rejectedPromise(err error) js.Value {
	return js.Global().Get("Promise").Call("reject", js.Global().Get("Error").New(err.Error()))
}
