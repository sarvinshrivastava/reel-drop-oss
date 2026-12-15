// Command genopenapi regenerates internal/app/openapi.json from internal/app/openapi.yaml.
//
// The output must equal JSON.stringify(YAML.parse(openapi.yaml)) byte for byte: compact, keys in authored
// order (JS puts integer-like keys first, ascending), no trailing newline. The converter refuses anything
// whose JS and Go renderings could differ (aliases, merge keys, non-string keys, exotic numbers, U+2028/9)
// instead of guessing. Run it from the go/ directory: go run ./scripts/genopenapi
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	srcPath = "internal/app/openapi.yaml"
	dstPath = "internal/app/openapi.json"
	// maxSafeInt is 2^53: JS rounds integers above it, Go would not.
	maxSafeInt = 1 << 53
)

var (
	intRe   = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	floatRe = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
	// arrayIndexRe matches the keys JS orders before all others: canonical non-negative integers below 2^32-1.
	arrayIndexRe = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

func main() {
	src, err := os.ReadFile(srcPath) //nolint:gosec // fixed repo-relative path, run from go/
	if err != nil {
		fmt.Fprintln(os.Stderr, "genopenapi: run it from the go/ directory:", err)
		os.Exit(1)
	}
	out, err := convert(src)
	if err != nil {
		fmt.Fprintln(os.Stderr, "genopenapi:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(dstPath, out, 0o600); err != nil { //nolint:gosec // constant repo-relative path
		fmt.Fprintln(os.Stderr, "genopenapi:", err)
		os.Exit(1)
	}
}

// convert turns one YAML document into the compact JSON JS would print for it.
func convert(src []byte) ([]byte, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(src))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("empty YAML document")
		}
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected exactly one YAML document")
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, errors.New("expected exactly one YAML document")
	}
	var buf bytes.Buffer
	if err := writeNode(&buf, doc.Content[0], "$"); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeNode(buf *bytes.Buffer, n *yaml.Node, path string) error {
	if n.Anchor != "" {
		return fmt.Errorf("%s: anchors are not supported", path)
	}
	if n.Kind != yaml.ScalarNode && n.Style&yaml.TaggedStyle != 0 {
		return fmt.Errorf("%s: explicitly tagged collections (%s) are not supported", path, n.Tag)
	}
	switch n.Kind {
	case yaml.AliasNode:
		return fmt.Errorf("%s: aliases are not supported", path)
	case yaml.MappingNode:
		return writeMapping(buf, n, path)
	case yaml.SequenceNode:
		buf.WriteByte('[')
		for i, c := range n.Content {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeNode(buf, c, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case yaml.ScalarNode:
		return writeScalar(buf, n, path)
	default:
		return fmt.Errorf("%s: unsupported YAML node kind %d", path, n.Kind)
	}
}

type pair struct {
	key string
	val *yaml.Node
}

func writeMapping(buf *bytes.Buffer, n *yaml.Node, path string) error {
	var pairs []pair
	index := map[string]int{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			return fmt.Errorf("%s: mapping key is not a scalar", path)
		}
		switch k.ShortTag() {
		case "!!merge":
			return fmt.Errorf("%s: merge keys are not supported", path)
		case "!!str":
		default:
			return fmt.Errorf("%s: mapping key %q is not a string", path, k.Value)
		}
		// Duplicate keys and __proto__ are refused: parsers disagree on them (JS objects merge or drop them).
		if _, ok := index[k.Value]; ok {
			return fmt.Errorf("%s: duplicate mapping key %q", path, k.Value)
		}
		if k.Value == "__proto__" {
			return fmt.Errorf("%s: mapping key __proto__ is not supported", path)
		}
		index[k.Value] = len(pairs)
		pairs = append(pairs, pair{k.Value, v})
	}
	ordered := orderLikeJS(pairs)
	buf.WriteByte('{')
	for i, p := range ordered {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := writeString(buf, p.key, path); err != nil {
			return err
		}
		buf.WriteByte(':')
		if err := writeNode(buf, p.val, path+"."+p.key); err != nil {
			return err
		}
	}
	buf.WriteByte('}')
	return nil
}

// orderLikeJS puts array-index keys first in ascending numeric order, then the rest in authored order.
func orderLikeJS(pairs []pair) []pair {
	var idx, rest []pair
	for _, p := range pairs {
		if n, err := strconv.ParseUint(p.key, 10, 64); err == nil && arrayIndexRe.MatchString(p.key) && n < math.MaxUint32 {
			idx = append(idx, p)
		} else {
			rest = append(rest, p)
		}
	}
	sort.SliceStable(idx, func(i, j int) bool {
		a, _ := strconv.ParseUint(idx[i].key, 10, 64)
		b, _ := strconv.ParseUint(idx[j].key, 10, 64)
		return a < b
	})
	return append(idx, rest...)
}

func writeScalar(buf *bytes.Buffer, n *yaml.Node, path string) error {
	switch n.ShortTag() {
	case "!!str", "!!timestamp", "!!binary":
		if n.ShortTag() == "!!binary" {
			return fmt.Errorf("%s: !!binary is not supported", path)
		}
		return writeString(buf, n.Value, path)
	case "!!null":
		buf.WriteString("null")
	case "!!bool":
		if n.Value != "true" && n.Value != "false" {
			return fmt.Errorf("%s: boolean %q is not plain true/false", path, n.Value)
		}
		buf.WriteString(n.Value)
	case "!!int":
		if !intRe.MatchString(n.Value) {
			return fmt.Errorf("%s: integer %q is not plain decimal", path, n.Value)
		}
		i, err := strconv.ParseInt(n.Value, 10, 64)
		if err != nil || i > maxSafeInt || i < -maxSafeInt {
			return fmt.Errorf("%s: integer %q is outside the JS safe range", path, n.Value)
		}
		buf.WriteString(strconv.FormatInt(i, 10))
	case "!!float":
		if !floatRe.MatchString(n.Value) {
			return fmt.Errorf("%s: float %q is not plain decimal (no .inf/.nan/.5)", path, n.Value)
		}
		f, err := strconv.ParseFloat(n.Value, 64)
		if err != nil || math.IsInf(f, 0) {
			return fmt.Errorf("%s: float %q is out of range", path, n.Value)
		}
		if f == 0 {
			buf.WriteByte('0')
			return nil
		}
		if a := math.Abs(f); a < 1e-6 || a >= 1e21 {
			return fmt.Errorf("%s: float %q needs JS exponent formatting, not supported", path, n.Value)
		}
		buf.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
	default:
		return fmt.Errorf("%s: unsupported scalar tag %s", path, n.ShortTag())
	}
	return nil
}

// writeString writes s as JS JSON.stringify would: no HTML escaping, and U+2028/U+2029 refused because
// Go escapes them and JS does not.
func writeString(buf *bytes.Buffer, s, path string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s: string is not valid UTF-8", path)
	}
	if strings.ContainsAny(s, "\u2028\u2029") {
		return fmt.Errorf("%s: string contains U+2028/U+2029", path)
	}
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return err
	}
	buf.Write(bytes.TrimSuffix(tmp.Bytes(), []byte("\n")))
	return nil
}
