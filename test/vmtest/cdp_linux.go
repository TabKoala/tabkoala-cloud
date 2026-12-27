package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// browser is a small CDP client: enough to open pages and run scripts in them.
type browser struct {
	conn *websocket.Conn
	gone chan struct{} // Closed when the session has ended.
	why  string        // The reason the gateway gave.

	mu    sync.Mutex
	next  int
	calls map[int]chan reply
}

type reply struct {
	ID     int
	Result json.RawMessage
	Error  *struct{ Message string }
}

func connect(link string) (*browser, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, link, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(-1)
	b := &browser{conn: conn, gone: make(chan struct{}), calls: map[int]chan reply{}}
	go func() {
		defer close(b.gone)
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				var closed websocket.CloseError
				if errors.As(err, &closed) {
					b.why = closed.Reason
				}
				return
			}
			var r reply
			if json.Unmarshal(data, &r) == nil && r.ID != 0 {
				b.mu.Lock()
				answer := b.calls[r.ID]
				delete(b.calls, r.ID)
				b.mu.Unlock()
				if answer != nil {
					answer <- r
				}
			}
		}
	}()
	return b, nil
}

func (b *browser) call(session, method string, params, result any) error {
	answer := make(chan reply, 1)
	b.mu.Lock()
	b.next++
	id := b.next
	b.calls[id] = answer
	b.mu.Unlock()
	data, err := json.Marshal(struct {
		ID        int    `json:"id"`
		SessionID string `json:"sessionId,omitempty"`
		Method    string `json:"method"`
		Params    any    `json:"params,omitempty"`
	}{id, session, method, params})
	if err != nil {
		return err
	}
	if err := b.conn.Write(context.Background(), websocket.MessageText, data); err != nil {
		return err
	}
	select {
	case r := <-answer:
		if r.Error != nil {
			return fmt.Errorf("%s: %s", method, r.Error.Message)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(r.Result, result)
	case <-b.gone:
		return errors.New("the session has ended")
	case <-time.After(3 * time.Minute):
		return fmt.Errorf("%s: no answer", method)
	}
}

type object = map[string]any

type page struct {
	b       *browser
	session string
}

// page opens an empty page. proxy is empty for the browser's own proxy, or the one for a new browser context.
func (b *browser) page(proxy string) (*page, error) {
	target := object{"url": "about:blank"}
	if proxy != "" {
		var c struct{ BrowserContextID string }
		if err := b.call("", "Target.createBrowserContext", object{"proxyServer": proxy}, &c); err != nil {
			return nil, err
		}
		target["browserContextId"] = c.BrowserContextID
	}
	var t struct{ TargetID string }
	if err := b.call("", "Target.createTarget", target, &t); err != nil {
		return nil, err
	}
	var a struct{ SessionID string }
	if err := b.call("", "Target.attachToTarget", object{"targetId": t.TargetID, "flatten": true}, &a); err != nil {
		return nil, err
	}
	return &page{b, a.SessionID}, nil
}

// open loads an address and waits until the page is complete.
func (p *page) open(address string) error {
	var n struct{ ErrorText string }
	if err := p.b.call(p.session, "Page.navigate", object{"url": address}, &n); err != nil {
		return err
	}
	if n.ErrorText != "" {
		return errors.New(n.ErrorText)
	}
	for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if state, err := p.run("document.readyState"); err != nil {
			return err
		} else if state == "complete" {
			return nil
		}
	}
	return errors.New("the page did not finish")
}

// run returns the value of a script as text. A script may return a promise.
func (p *page) run(script string) (string, error) {
	var r struct {
		Result           struct{ Value any }
		ExceptionDetails *struct{ Text string }
	}
	if err := p.b.call(p.session, "Runtime.evaluate", object{"expression": script, "awaitPromise": true, "returnByValue": true}, &r); err != nil {
		return "", err
	}
	if r.ExceptionDetails != nil {
		return "", errors.New(r.ExceptionDetails.Text)
	}
	return fmt.Sprint(r.Result.Value), nil
}
