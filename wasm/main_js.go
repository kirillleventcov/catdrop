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
	"os"
	"syscall/js"
	"time"

	"github.com/kirillleventcov/catdrop/internal/transport"
)

// dialTimeout bounds bringing the tunnel up, including handshake retries,
// for a caller that names no timeout of its own.
const dialTimeout = 60 * time.Second

func main() {
	// The tunnel's packages log their comings and goings, which in a browser
	// is the console of somebody who only opened a link.
	log.SetOutput(io.Discard)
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
//	  timeout: number,     // milliseconds to try for; a minute if absent
//	  signal: AbortSignal, // gives up when it fires
//	  verbose: bool,
//	})
//
// What it rejects with has a code: "invitation" for a token that is not one,
// "aborted" when signal fired, and "unreachable" when the sender did not
// answer, for whatever reason: from here they all look alike.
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
	timeout := dialTimeout
	if t := opts.Get("timeout"); t.Type() == js.TypeNumber && t.Int() > 0 {
		timeout = time.Duration(t.Int()) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	unhook := onAbort(opts.Get("signal"), cancel)

	return makePromise(func() (any, error) {
		defer unhook()
		defer cancel()
		if token == "" {
			return nil, coded{"invitation", errors.New("token is required")}
		}
		if port <= 0 || port > 65535 {
			return nil, coded{"invitation", fmt.Errorf("port %d is out of range", port)}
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
			log.SetOutput(os.Stderr)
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
			return nil, coded{"invitation", err}
		}

		conn, err := cl.Dial(ctx, uint16(port))
		if err != nil {
			cl.Close()
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, coded{"aborted", err}
			}
			return nil, coded{"unreachable", err}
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

// coded is an error that says what kind it is in a word a program can act
// on. It reaches JavaScript as the Error's code property.
type coded struct {
	code string
	error
}

func (e coded) Unwrap() error { return e.error }

func jsError(err error) js.Value {
	e := js.Global().Get("Error").New(err.Error())
	if c, ok := errors.AsType[coded](err); ok {
		e.Set("code", c.code)
	}
	return e
}

// onAbort calls f when signal, an AbortSignal or nothing at all, fires. The
// function it returns stops listening.
func onAbort(signal js.Value, f func()) (stop func()) {
	if signal.Type() != js.TypeObject {
		return func() {}
	}
	if signal.Get("aborted").Truthy() {
		f()
		return func() {}
	}
	listener := js.FuncOf(func(js.Value, []js.Value) any {
		f()
		return nil
	})
	signal.Call("addEventListener", "abort", listener)
	return func() {
		signal.Call("removeEventListener", "abort", listener)
		listener.Release()
	}
}

func makePromise(f func() (any, error)) js.Value {
	handler := js.FuncOf(func(this js.Value, args []js.Value) any {
		resolve, reject := args[0], args[1]
		go func() {
			if res, err := f(); err == nil {
				resolve.Invoke(res)
			} else {
				reject.Invoke(jsError(err))
			}
		}()
		return nil
	})
	// A Promise runs its executor before the constructor returns, so the
	// function has done its work by then. Kept, one would be lost to every
	// read of a transfer.
	defer handler.Release()
	return js.Global().Get("Promise").New(handler)
}

func rejectedPromise(err error) js.Value {
	return js.Global().Get("Promise").Call("reject", jsError(err))
}
