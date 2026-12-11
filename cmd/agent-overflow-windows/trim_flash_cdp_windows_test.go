//go:build windows

package main

// Minimal Chrome DevTools Protocol client over the WebView2 remote
// debugging port, for the trim flash experiment: commands, the tracing
// event stream, and screenshot extraction from the trace.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type cdpClient struct {
	conn *websocket.Conn

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan cdpReply
	trace   []json.RawMessage
	done    chan struct{} // Tracing.tracingComplete
	readErr error
}

type cdpReply struct {
	Result json.RawMessage
	Err    error
}

// dialCDPPage attaches to the page target whose URL starts with pageURL.
func dialCDPPage(ctx context.Context, port int, pageURL string) (*cdpClient, error) {
	var targets []struct {
		Type, URL            string
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/list", port), nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			err = json.NewDecoder(resp.Body).Decode(&targets)
			_ = resp.Body.Close()
		}
		if err == nil {
			for _, tg := range targets {
				if tg.Type == "page" && strings.HasPrefix(tg.URL, pageURL) {
					conn, _, err := websocket.Dial(ctx, tg.WebSocketDebuggerURL, nil)
					if err != nil {
						return nil, fmt.Errorf("dial %s: %w", tg.WebSocketDebuggerURL, err)
					}
					conn.SetReadLimit(1 << 30)
					c := &cdpClient{conn: conn, pending: map[int64]chan cdpReply{}}
					go c.readLoop()
					return c, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("no page target for %s on port %d (last error %v, targets %+v)", pageURL, port, err, targets)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func (c *cdpClient) readLoop() {
	for {
		_, data, err := c.conn.Read(context.Background())
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			for id, ch := range c.pending {
				ch <- cdpReply{Err: err}
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}
		var msg struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		c.mu.Lock()
		switch {
		case msg.ID != 0:
			if ch, ok := c.pending[msg.ID]; ok {
				delete(c.pending, msg.ID)
				if msg.Error != nil {
					ch <- cdpReply{Err: fmt.Errorf("cdp error %d: %s", msg.Error.Code, msg.Error.Message)}
				} else {
					ch <- cdpReply{Result: msg.Result}
				}
			}
		case msg.Method == "Tracing.dataCollected":
			var p struct {
				Value []json.RawMessage `json:"value"`
			}
			if json.Unmarshal(msg.Params, &p) == nil {
				c.trace = append(c.trace, p.Value...)
			}
		case msg.Method == "Tracing.tracingComplete":
			if c.done != nil {
				close(c.done)
				c.done = nil
			}
		}
		c.mu.Unlock()
	}
}

func (c *cdpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	if c.readErr != nil {
		err := c.readErr
		c.mu.Unlock()
		return nil, err
	}
	c.nextID++
	id := c.nextID
	ch := make(chan cdpReply, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	if params == nil {
		params = struct{}{}
	}
	body, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := c.conn.Write(ctx, websocket.MessageText, body); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, fmt.Errorf("%s: %w", method, r.Err)
		}
		return r.Result, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

// eval runs expression in the page, awaiting a returned promise, and
// returns the JSON value.
func (c *cdpClient) eval(ctx context.Context, expression string) (json.RawMessage, error) {
	res, err := c.call(ctx, "Runtime.evaluate", map[string]any{
		"expression": expression, "awaitPromise": true, "returnByValue": true,
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, err
	}
	if r.ExceptionDetails != nil {
		return nil, fmt.Errorf("evaluate %q: %s", expression, r.ExceptionDetails.Text)
	}
	return r.Result.Value, nil
}

// mark writes a TimeStamp event into the running trace.
func (c *cdpClient) mark(ctx context.Context, name string) error {
	_, err := c.eval(ctx, fmt.Sprintf("console.timeStamp(%q)", "mark:"+name))
	return err
}

func (c *cdpClient) startTrace(ctx context.Context) error {
	c.mu.Lock()
	c.trace = nil
	c.done = make(chan struct{})
	c.mu.Unlock()
	_, err := c.call(ctx, "Tracing.start", map[string]any{
		"traceConfig": map[string]any{
			"recordMode": "recordContinuously",
			"includedCategories": []string{
				"disabled-by-default-devtools.screenshot",
				"devtools.timeline",
			},
		},
		"transferMode": "ReportEvents",
	})
	return err
}

type traceMark struct {
	Name string `json:"name"`
	TsUs int64  `json:"tsUs"`
}

type cdpTrace struct {
	Frames []flashFrame
	JPEGs  [][]byte
	Marks  []traceMark
}

func (c *cdpClient) stopTrace(ctx context.Context) (cdpTrace, error) {
	c.mu.Lock()
	done := c.done
	c.mu.Unlock()
	if _, err := c.call(ctx, "Tracing.end", nil); err != nil {
		return cdpTrace{}, err
	}
	select {
	case <-done:
	case <-ctx.Done():
		return cdpTrace{}, errors.New("Tracing.tracingComplete never arrived")
	}
	c.mu.Lock()
	events := c.trace
	c.trace = nil
	c.mu.Unlock()

	type shot struct {
		ts  int64
		jpg []byte
	}
	var shots []shot
	var out cdpTrace
	for _, raw := range events {
		var ev struct {
			Name string `json:"name"`
			Ts   int64  `json:"ts"`
			Args struct {
				Snapshot string `json:"snapshot"`
				Data     struct {
					Message string `json:"message"`
				} `json:"data"`
			} `json:"args"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			continue
		}
		switch ev.Name {
		case "Screenshot":
			b, err := base64.StdEncoding.DecodeString(ev.Args.Snapshot)
			if err == nil {
				shots = append(shots, shot{ev.Ts, b})
			}
		case "TimeStamp":
			if name, ok := strings.CutPrefix(ev.Args.Data.Message, "mark:"); ok {
				out.Marks = append(out.Marks, traceMark{Name: name, TsUs: ev.Ts})
			}
		}
	}
	sort.Slice(shots, func(i, j int) bool { return shots[i].ts < shots[j].ts })
	sort.Slice(out.Marks, func(i, j int) bool { return out.Marks[i].TsUs < out.Marks[j].TsUs })
	for _, s := range shots {
		img, err := jpeg.Decode(bytes.NewReader(s.jpg))
		if err != nil {
			continue
		}
		out.Frames = append(out.Frames, imageToFrame(img, s.ts))
		out.JPEGs = append(out.JPEGs, s.jpg)
	}
	return out, nil
}

func (c *cdpClient) broken() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErr != nil
}

func (c *cdpClient) close() { _ = c.conn.Close(websocket.StatusNormalClosure, "") }
