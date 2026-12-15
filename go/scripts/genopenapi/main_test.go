package main

import (
	"strings"
	"testing"
)

func TestConvertOutput(t *testing.T) {
	cases := []struct{ name, yaml, want string }{
		{"authored key order", "b: 1\na: 2\n", `{"b":1,"a":2}`},
		{"integer-like keys first ascending, like JS", "x: 1\n\"503\": 2\n\"200\": 3\n", `{"200":3,"503":2,"x":1}`},
		{"leading-zero key is not an index", "b: 1\n\"01\": 2\n", `{"b":1,"01":2}`},
		{"float 1.0 prints as 1", "n: 1.0\n", `{"n":1}`},
		{"float keeps fraction", "n: 0.25\n", `{"n":0.25}`},
		{"html is not escaped", "s: \"<a&b>\"\n", `{"s":"<a&b>"}`},
		{"quoted number stays a string", "s: \"200\"\n", `{"s":"200"}`},
		{"bool and null", "t: true\nf: false\nn: null\ne:\n", `{"t":true,"f":false,"n":null,"e":null}`},
		{"flow mapping and sequence", "m: {a: 1, b: [x, 2]}\n", `{"m":{"a":1,"b":["x",2]}}`},
		{"literal block scalar keeps its newline", "d: |\n  one\n  two\n", `{"d":"one\ntwo\n"}`},
		{"literal block scalar with strip chomping", "d: |-\n  one\n  two\n", `{"d":"one\ntwo"}`},
		{"folded block scalar", "d: >\n  one\n  two\n", `{"d":"one two\n"}`},
		{"control characters", "s: \"a\\tb\\u0001\"\n", `{"s":"a\tb\u0001"}`},
		{"no trailing newline", "a: 1\n", `{"a":1}`},
		{"exponent integers", "a: 1e3\nb: 1E5\nc: 0.000001\n", `{"a":1000,"b":100000,"c":0.000001}`},
		{"backspace and form feed", "s: \"\\b\\f\"\n", `{"s":"\b\f"}`},
		{"negative zero prints as 0", "n: -0.0\n", `{"n":0}`},
		{"unquoted date stays a string", "d: 2001-02-03\n", `{"d":"2001-02-03"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := convert([]byte(c.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Fatalf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestConvertRefuses(t *testing.T) {
	cases := []struct{ name, yaml, errPart string }{
		{"alias", "a: &x 1\nb: *x\n", "anchors"},
		{"anchor", "a: &x 1\n", "anchors"},
		{"merge key", "m:\n  <<: {a: 1}\n", "merge keys"},
		{"merge key via alias", "base: &b {a: 1}\nm:\n  <<: *b\n", "anchors"},
		{"non-string key", "1: a\n", "not a string"},
		{"u2028", "s: \"a\u2028b\"\n", "U+2028"},
		{"u2029", "s: \"a\u2029b\"\n", "U+2028"},
		{"int above 2^53", "n: 9007199254740993\n", "safe range"},
		{"inf", "n: .inf\n", "plain decimal"},
		{"nan", "n: .nan\n", "plain decimal"},
		{"hex int", "n: 0x1F\n", "plain decimal"},
		{"tiny float", "n: 1e-7\n", "exponent"},
		{"float at 1e21", "n: 1e21\n", "exponent"},
		{"binary", "n: !!binary aGk=\n", "binary"},
		{"tagged mapping", "m: !!set {a, b}\n", "tagged collections"},
		{"tagged sequence", "s: !!omap [a: 1]\n", "tagged collections"},
		{"empty document", "# nothing here\n", "empty YAML"},
		{"duplicate key", "a: 1\nb: 2\na: 3\n", "duplicate mapping key"},
		{"__proto__ key", "__proto__: {x: 1}\n", "__proto__"},
		{"two documents", "a: 1\n---\nb: 2\n", "exactly one"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := convert([]byte(c.yaml))
			if err == nil || !strings.Contains(err.Error(), c.errPart) {
				t.Fatalf("err = %v, want it to contain %q", err, c.errPart)
			}
		})
	}
}
