package recap

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/dop251/goja"
)

// The web app's recap code — the prompt, the write-and-review loop, the
// pictures filled from the data, the page served around the model's HTML —
// bundled into one script by tokitoki-nextjs's
// packages/recap-skills/cli/bundle.mjs and copied here by
// `make recap-bundle`. Running it rather than a Go copy of it is what keeps a
// recap written by the CLI the same page the server would write.
//
// Stored gzipped (3 MB of script and pictures as 1.6 MB), unpacked once,
// the first time a recap is written.
//
//go:embed bundle/recap-cli.js.gz
var bundleGz []byte

func bundleJS() (string, error) {
	r, err := gzip.NewReader(bytes.NewReader(bundleGz))
	if err != nil {
		return "", err
	}
	defer r.Close()
	raw, err := io.ReadAll(r)
	return string(raw), err
}

var (
	compileOnce sync.Once
	compiled    *goja.Program
	compileErr  error
)

// Turn is one model answer, as the bundle's model loop reads it.
type Turn struct {
	Text         string `json:"text"`
	Model        string `json:"model"`
	InputTokens  int    `json:"inputTokens"`
	OutputTokens int    `json:"outputTokens"`
	// Finish is "stop", or "length" when the answer hit the output limit.
	Finish string `json:"finish"`
}

// Message is one turn of the conversation the bundle hands the model.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Completion is what the bundle asks the model for: the system prompt and
// the conversation so far.
type Completion struct {
	System   string    `json:"system"`
	Messages []Message `json:"messages"`
}

// Engine runs the bundle. It is not safe for concurrent use: one recap at a
// time, which is all the CLI writes.
type Engine struct {
	vm  *goja.Runtime
	api *goja.Object
}

// NewEngine loads the bundle. complete answers each model turn; log hears
// each review that sent a draft back.
func NewEngine(complete func(Completion) (Turn, error), log func(string)) (*Engine, error) {
	compileOnce.Do(func() {
		var src string
		if src, compileErr = bundleJS(); compileErr == nil {
			compiled, compileErr = goja.Compile("recap-cli.js", src, true)
		}
	})
	if compileErr != nil {
		return nil, compileErr
	}
	vm := goja.New()
	vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
	if err := vm.Set("__recapComplete", func(call goja.FunctionCall) goja.Value {
		var req Completion
		if err := json.Unmarshal([]byte(call.Argument(0).String()), &req); err != nil {
			panic(vm.NewGoError(err))
		}
		turn, err := complete(req)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		out, _ := json.Marshal(turn)
		return vm.ToValue(string(out))
	}); err != nil {
		return nil, err
	}
	if err := vm.Set("__recapLog", func(line string) {
		if log != nil {
			log(line)
		}
	}); err != nil {
		return nil, err
	}
	if _, err := vm.RunProgram(compiled); err != nil {
		return nil, fmt.Errorf("recap bundle: %w", err)
	}
	api := vm.Get("RecapCLI")
	if api == nil || goja.IsUndefined(api) {
		return nil, errors.New("recap bundle: RecapCLI is missing")
	}
	return &Engine{vm: vm, api: api.ToObject(vm)}, nil
}

// call runs one of the bundle's functions with its argument as JSON, waits
// out a promise it returns (everything it awaits settles inside the call:
// the model turns are synchronous calls out to Go), and decodes the result
// into out.
func (e *Engine) call(name string, arg any, out any) error {
	fn, ok := goja.AssertFunction(e.api.Get(name))
	if !ok {
		return fmt.Errorf("recap bundle: no function %s", name)
	}
	raw, err := json.Marshal(arg)
	if err != nil {
		return err
	}
	parsed, err := e.vm.RunString("(" + string(raw) + ")")
	if err != nil {
		return err
	}
	value, err := fn(goja.Undefined(), parsed)
	if err != nil {
		return unwrap(err)
	}
	if p, ok := value.Export().(*goja.Promise); ok {
		switch p.State() {
		case goja.PromiseStateFulfilled:
			value = p.Result()
		case goja.PromiseStateRejected:
			return unwrap(rejection(p.Result()))
		default:
			return fmt.Errorf("recap bundle: %s did not settle", name)
		}
	}
	if out == nil {
		return nil
	}
	if s, ok := out.(*string); ok {
		*s = value.String()
		return nil
	}
	encoded, err := json.Marshal(value.Export())
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, out)
}

// rejection is a rejected promise's reason as an error, the Go error it
// carries when a call out to Go failed.
func rejection(reason goja.Value) error {
	if obj, ok := reason.(*goja.Object); ok {
		if goErr, ok := obj.Export().(error); ok {
			return goErr
		}
		if msg := obj.Get("message"); msg != nil && !goja.IsUndefined(msg) {
			return errors.New(msg.String())
		}
	}
	return errors.New(reason.String())
}

// unwrap returns the Go error a JavaScript exception carries, if it carries one.
func unwrap(err error) error {
	var ex *goja.Exception
	if errors.As(err, &ex) {
		if goErr, ok := ex.Value().Export().(error); ok {
			return goErr
		}
		return errors.New(ex.Value().String())
	}
	return err
}

// Holidays is the bundle's holidaysBetween, for get_holidays.
func (e *Engine) Holidays(country *string, locale, from, to string) ([]Holiday, error) {
	var out []Holiday
	err := e.call("holidays", map[string]any{"country": country, "locale": locale, "from": from, "to": to}, &out)
	return out, err
}

// CodeLanguages is the names people code in, of those given.
func (e *Engine) CodeLanguages(names []string) ([]string, error) {
	out := []string{}
	err := e.call("codeLanguages", names, &out)
	return out, err
}
