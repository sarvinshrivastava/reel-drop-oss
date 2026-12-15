package app

import "github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/jsfmt"

// Unexported names kept for the app's call sites; the code lives in internal/platform/jsfmt.

func isoMs(ms int64) string                   { return jsfmt.ISOMs(ms) }
func jsNumber(raw string) (float64, bool)     { return jsfmt.Number(raw) }
func jsIsInteger(f float64) bool              { return jsfmt.IsInteger(f) }
func jsString(v any) string                   { return jsfmt.String(v) }
func jsonJS(v any) ([]byte, error)            { return jsfmt.JSON(v) }
func utf16Len(s string) int                   { return jsfmt.UTF16Len(s) }
func parseInstant(raw string) (int64, string) { return jsfmt.ParseInstant(raw) }
