package main

// An order-preserving JSON document, so that a robot.json the site writes keeps
// the layout people wrote it in (and versions diff cleanly), plus the paths the
// settings live at: a component's or service's attributes, by its name.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// node is a JSON value: an object (keys in order), an array, or a scalar.
// raw is the value's text as read; a node not changed since (dirty false) is
// written back exactly as it was, so untouched parts keep their layout.
type node struct {
	keys  []string
	obj   map[string]*node
	arr   []*node
	val   any // scalar (string, json.Number, bool, nil) when obj and arr are nil
	kind  byte
	raw   []byte
	dirty bool
}

const (
	kObject = 'o'
	kArray  = 'a'
	kScalar = 's'
)

func parseDoc(b []byte) (*node, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	n, err := decodeNode(d, b)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data after the JSON document")
	}
	return n, nil
}

// valueStart is where the next value begins: after the last token, past
// white space and the ':' or ',' before it.
func valueStart(src []byte, off int64) int64 {
	for off < int64(len(src)) {
		switch src[off] {
		case ' ', '\t', '\n', '\r', ':', ',':
			off++
			continue
		}
		break
	}
	return off
}

func decodeNode(d *json.Decoder, src []byte) (*node, error) {
	start := valueStart(src, d.InputOffset())
	n, err := decodeValue(d, src)
	if err != nil {
		return nil, err
	}
	n.raw = src[start:d.InputOffset()]
	return n, nil
}

func decodeValue(d *json.Decoder, src []byte) (*node, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch v := t.(type) {
	case json.Delim:
		switch v {
		case '{':
			n := &node{kind: kObject, obj: map[string]*node{}}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				k := kt.(string)
				c, err := decodeNode(d, src)
				if err != nil {
					return nil, err
				}
				if _, dup := n.obj[k]; !dup {
					n.keys = append(n.keys, k)
				}
				n.obj[k] = c
			}
			_, err := d.Token() // }
			return n, err
		case '[':
			n := &node{kind: kArray}
			for d.More() {
				c, err := decodeNode(d, src)
				if err != nil {
					return nil, err
				}
				n.arr = append(n.arr, c)
			}
			_, err := d.Token() // ]
			return n, err
		}
		return nil, fmt.Errorf("unexpected %v", v)
	default:
		return &node{kind: kScalar, val: v}, nil
	}
}

// fromValue builds a node from a plain Go value (maps get sorted keys).
func fromValue(v any) *node {
	switch x := v.(type) {
	case *node:
		return x
	case map[string]any:
		n := &node{kind: kObject, obj: map[string]*node{}}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			n.keys = append(n.keys, k)
			n.obj[k] = fromValue(x[k])
		}
		return n
	case []any:
		n := &node{kind: kArray}
		for _, e := range x {
			n.arr = append(n.arr, fromValue(e))
		}
		return n
	case []string:
		n := &node{kind: kArray}
		for _, e := range x {
			n.arr = append(n.arr, &node{kind: kScalar, val: e})
		}
		return n
	case float64:
		return &node{kind: kScalar, val: json.Number(formatNumber(x))}
	case int:
		return &node{kind: kScalar, val: json.Number(fmt.Sprint(x))}
	default:
		return &node{kind: kScalar, val: v}
	}
}

// value turns a node into a plain Go value (numbers as float64).
func (n *node) value() any {
	switch n.kind {
	case kObject:
		m := map[string]any{}
		for _, k := range n.keys {
			m[k] = n.obj[k].value()
		}
		return m
	case kArray:
		out := make([]any, 0, len(n.arr))
		for _, c := range n.arr {
			out = append(out, c.value())
		}
		return out
	}
	if num, ok := n.val.(json.Number); ok {
		f, err := num.Float64()
		if err == nil {
			return f
		}
		return num.String()
	}
	return n.val
}

func (n *node) clone() *node {
	c := &node{kind: n.kind, val: n.val, raw: n.raw, dirty: n.dirty}
	if n.kind == kObject {
		c.obj = map[string]*node{}
		c.keys = append([]string(nil), n.keys...)
		for k, v := range n.obj {
			c.obj[k] = v.clone()
		}
	}
	for _, e := range n.arr {
		c.arr = append(c.arr, e.clone())
	}
	return c
}

func (n *node) get(k string) *node {
	if n == nil || n.kind != kObject {
		return nil
	}
	return n.obj[k]
}

func (n *node) set(k string, v *node) {
	if _, ok := n.obj[k]; !ok {
		n.keys = append(n.keys, k)
	}
	n.obj[k] = v
	n.dirty = true
}

// marshal writes the document with two-space indentation, keeping short
// arrays of scalars on one line ("swim_windows": ["14:00-18:00"]).
func (n *node) marshal() []byte {
	var b bytes.Buffer
	n.write(&b, 0)
	b.WriteByte('\n')
	return b.Bytes()
}

func (n *node) write(b *bytes.Buffer, depth int) {
	if !n.dirty && n.raw != nil {
		b.Write(n.raw)
		return
	}
	ind := strings.Repeat("  ", depth+1)
	switch n.kind {
	case kObject:
		if len(n.keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{\n")
		for i, k := range n.keys {
			kb, _ := json.Marshal(k)
			b.WriteString(ind)
			b.Write(kb)
			b.WriteString(": ")
			n.obj[k].write(b, depth+1)
			if i < len(n.keys)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString(strings.Repeat("  ", depth))
		b.WriteByte('}')
	case kArray:
		if len(n.arr) == 0 {
			b.WriteString("[]")
			return
		}
		flat := true
		for _, c := range n.arr {
			if c.kind != kScalar {
				flat = false
			}
		}
		if flat {
			b.WriteByte('[')
			for i, c := range n.arr {
				if i > 0 {
					b.WriteString(", ")
				}
				c.write(b, depth)
			}
			b.WriteByte(']')
			return
		}
		b.WriteString("[\n")
		for i, c := range n.arr {
			b.WriteString(ind)
			c.write(b, depth+1)
			if i < len(n.arr)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString(strings.Repeat("  ", depth))
		b.WriteByte(']')
	default:
		if num, ok := n.val.(json.Number); ok {
			b.WriteString(num.String())
			return
		}
		vb, _ := json.Marshal(n.val)
		b.Write(vb)
	}
}

// attrs returns the attributes object of the component or service named name
// (nil if there is none). With forWrite, it and everything above it are
// marked changed (and a missing attributes object is added).
func (n *node) attrs(name string, forWrite ...bool) *node {
	write := len(forWrite) > 0 && forWrite[0]
	for _, section := range []string{"components", "services"} {
		list := n.get(section)
		if list == nil {
			continue
		}
		for _, item := range list.arr {
			if nm := item.get("name"); nm != nil && nm.val == name {
				a := item.get("attributes")
				if a == nil && !write {
					return &node{kind: kObject, obj: map[string]*node{}}
				}
				if a == nil {
					a = &node{kind: kObject, obj: map[string]*node{}}
					item.set("attributes", a)
				}
				if write {
					n.dirty, list.dirty, item.dirty = true, true, true
				}
				return a
			}
		}
	}
	return nil
}

// path is where a setting lives: an attribute of a named component/service.
type path struct{ unit, attr string }

func (p path) String() string { return p.unit + "." + p.attr }

func parsePath(s string) (path, error) {
	u, a, ok := strings.Cut(s, ".")
	if !ok || u == "" || a == "" {
		return path{}, fmt.Errorf("bad setting path %q", s)
	}
	return path{u, a}, nil
}

// lookup returns the value at p, and whether the unit exists and has it.
func (n *node) lookup(p path) (any, bool) {
	a := n.attrs(p.unit)
	if a == nil {
		return nil, false
	}
	v := a.get(p.attr)
	if v == nil {
		return nil, false
	}
	return v.value(), true
}

// put sets the value at p; false if the unit does not exist.
func (n *node) put(p path, v any) bool {
	a := n.attrs(p.unit, true)
	if a == nil {
		return false
	}
	a.set(p.attr, fromValue(v))
	return true
}

func formatNumber(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}
