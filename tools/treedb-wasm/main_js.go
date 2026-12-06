//go:build js && wasm

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"syscall/js"

	"github.com/snissn/pequalnp-index/tools/internal/searchdb"
	"github.com/snissn/gomap/TreeDB/readonly"
)

type request struct {
	args  js.Value
	reply js.Value
}

func main() {
	queue := make(chan request, 1)
	handler := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) != 2 || args[1].Type() != js.TypeFunction {
			return false
		}
		select {
		case queue <- request{args[0], args[1]}:
			return true
		default:
			return false
		}
	})
	defer handler.Release()

	js.Global().Set("treedbRequest", handler)
	js.Global().Call("treedbReady")

	var eng *searchdb.Engine
	for req := range queue {
		next, result, err := dispatch(eng, req.args)
		eng = next
		if err != nil {
			req.reply.Invoke(jsError(err), js.Null())
		} else {
			req.reply.Invoke(js.Null(), result)
		}
	}
}

func jsError(err error) js.Value {
	obj := js.Global().Get("Object").New()
	obj.Set("error", err.Error())
	return obj
}

func jsJSON(v any) (js.Value, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return js.Null(), err
	}
	return js.Global().Get("JSON").Call("parse", string(b)), nil
}

func stringField(a js.Value, key, def string) string {
	v := a.Get(key)
	if v.Type() == js.TypeString {
		return v.String()
	}
	return def
}

func boolField(a js.Value, key string) bool {
	v := a.Get(key)
	if v.Type() == js.TypeBoolean {
		return v.Bool()
	}
	return false
}

func intField(a js.Value, key string, def int) int {
	v := a.Get(key)
	if v.Type() == js.TypeNumber {
		return v.Int()
	}
	return def
}

func uint64Field(a js.Value, key string) uint64 {
	v := a.Get(key)
	if v.Type() == js.TypeNumber {
		f := v.Float()
		if f > 0 {
			return uint64(f)
		}
	}
	return 0
}

type readResult struct {
	data []byte
	err  error
}

type jsRemoteReaderAt struct {
	path string
	size int64
}

func (r *jsRemoteReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}
	want := len(p)
	hitEOF := false
	if off+int64(want) > r.size {
		want = int(r.size - off)
		hitEOF = true
	}

	ch := make(chan readResult, 1)
	cb := js.FuncOf(func(_ js.Value, args []js.Value) any {
		var res readResult
		switch {
		case len(args) > 0 && !args[0].IsNull() && !args[0].IsUndefined():
			msg := args[0].String()
			if args[0].Type() == js.TypeObject {
				if m := args[0].Get("message"); m.Type() == js.TypeString && m.String() != "" {
					msg = m.String()
				}
			}
			res.err = errors.New(msg)
		case len(args) >= 2 && !args[1].IsNull() && !args[1].IsUndefined():
			n := args[1].Get("byteLength").Int()
			buf := make([]byte, n)
			if n > 0 {
				js.CopyBytesToGo(buf, args[1])
			}
			res.data = buf
		default:
			res.err = errors.New("treedbReadRemoteRange returned no data")
		}
		select {
		case ch <- res:
		default:
		}
		return nil
	})
	defer cb.Release()

	js.Global().Call("treedbReadRemoteRange", r.path, float64(off), want, cb)
	res := <-ch
	if res.err != nil {
		return 0, res.err
	}
	n := copy(p, res.data)
	if hitEOF || n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *jsRemoteReaderAt) Close() error {
	return nil
}

func parseRemoteSegments(a js.Value) ([]readonly.RemoteSegment, error) {
	raw := a.Get("remoteSegments")
	if raw.IsUndefined() || raw.IsNull() {
		return nil, nil
	}
	if raw.Type() != js.TypeObject {
		return nil, errors.New("remoteSegments must be an array")
	}
	length := raw.Length()
	if length == 0 {
		return nil, nil
	}
	segs := make([]readonly.RemoteSegment, 0, length)
	for i := 0; i < length; i++ {
		item := raw.Index(i)
		if item.Type() != js.TypeObject || item.IsNull() {
			return nil, fmt.Errorf("remoteSegments[%d] must be an object", i)
		}
		p := stringField(item, "path", "")
		if p == "" {
			return nil, fmt.Errorf("remoteSegments[%d].path is required", i)
		}
		sizeVal := item.Get("size")
		if sizeVal.Type() != js.TypeNumber {
			return nil, fmt.Errorf("remoteSegments[%d].size must be a number", i)
		}
		sz := int64(sizeVal.Float())
		if sz < 0 {
			return nil, fmt.Errorf("remoteSegments[%d].size must be non-negative", i)
		}
		r := &jsRemoteReaderAt{path: p, size: sz}
		segs = append(segs, readonly.RemoteSegment{
			Path:   p,
			Size:   sz,
			Reader: r,
			Closer: r,
		})
	}
	return segs, nil
}

func dispatch(eng *searchdb.Engine, a js.Value) (*searchdb.Engine, js.Value, error) {
	null := js.Null()
	if a.Type() != js.TypeObject || a.IsNull() || a.Get("op").Type() != js.TypeString {
		return eng, null, errors.New("invalid TreeDB request")
	}
	op := a.Get("op").String()

	if op == "open" {
		if eng != nil {
			_ = eng.Close()
			eng = nil
		}
		dir := stringField(a, "dir", "/db")
		remoteSegs, err := parseRemoteSegments(a)
		if err != nil {
			return nil, null, err
		}
		var next *searchdb.Engine
		if len(remoteSegs) > 0 {
			next, err = searchdb.OpenEngineReadOnlyRemote(dir, remoteSegs)
		} else {
			next, err = searchdb.OpenEngine(dir)
		}
		if err != nil {
			return nil, null, err
		}
		out, err := jsJSON(map[string]any{
			"ok":       true,
			"manifest": next.Manifest(),
		})
		if err != nil {
			_ = next.Close()
			return nil, null, err
		}
		return next, out, nil
	}

	if eng == nil {
		return nil, null, errors.New("TreeDB is not open")
	}

	switch op {
	case "close":
		err := eng.Close()
		out, jErr := jsJSON(map[string]any{"ok": true})
		if err != nil {
			return nil, null, err
		}
		return nil, out, jErr

	case "stats":
		out, err := jsJSON(eng.Stats())
		return eng, out, err

	case "search":
		q := searchdb.SearchQuery{
			Q:            stringField(a, "q", ""),
			Lab:          stringField(a, "lab", ""),
			Area:         stringField(a, "area", ""),
			Subarea:      stringField(a, "subarea", ""),
			Kind:         stringField(a, "kind", ""),
			MegaOnly:     boolField(a, "megaOnly"),
			CarriersOnly: boolField(a, "carriersOnly"),
			Sort:         stringField(a, "sort", "relevance"),
			Limit:        intField(a, "limit", searchdb.DefaultSearchLimit),
			Offset:       intField(a, "offset", 0),
		}
		res, err := eng.Search(q)
		if err != nil {
			return eng, null, err
		}
		out, err := jsJSON(res)
		return eng, out, err

	case "module":
		mod := stringField(a, "module", "")
		if mod == "" {
			return eng, null, errors.New("module parameter is required")
		}
		res, err := eng.Module(mod)
		if err != nil {
			return eng, null, err
		}
		out, err := jsJSON(res)
		return eng, out, err

	case "atlas":
		res, err := eng.Atlas()
		if err != nil {
			return eng, null, err
		}
		out, err := jsJSON(res)
		return eng, out, err

	case "areaDetail":
		area := stringField(a, "area", "")
		if area == "" {
			return eng, null, errors.New("area parameter is required")
		}
		subarea := stringField(a, "subarea", "")
		res, err := eng.AreaDetail(area, subarea)
		if err != nil {
			return eng, null, err
		}
		out, err := jsJSON(res)
		return eng, out, err

	case "paper":
		id := stringField(a, "id", "")
		if id == "" {
			return eng, null, errors.New("id parameter is required")
		}
		limit := intField(a, "limit", 60)
		res, err := eng.PaperDetail(id, limit)
		if err != nil {
			return eng, null, err
		}
		out, err := jsJSON(res)
		return eng, out, err

	case "randomMega":
		area := stringField(a, "area", "")
		seed := uint64Field(a, "seed")
		res, err := eng.RandomMega(area, seed)
		if err != nil {
			return eng, null, err
		}
		out, err := jsJSON(res)
		return eng, out, err

	default:
		return eng, null, fmt.Errorf("unknown TreeDB operation %q", op)
	}
}
