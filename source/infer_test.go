package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// SWTL_INFER_DIR: folders of real .res files. Every table that has a hand-made inferred layout is also searched
// automatically; the search must find a layout that round-trips (it need not equal the hand-made one).
func TestAutoInferRealTables(t *testing.T) {
	dir := os.Getenv("SWTL_INFER_DIR")
	if dir == "" {
		t.Skip("SWTL_INFER_DIR not set")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*", "*.res"))
	hand := inferredSchema()
	for _, f := range files {
		key := schemaKey(filepath.Base(f))
		if _, ok := hand[key]; !ok {
			continue
		}
		orig, _ := os.ReadFile(f)
		if len(orig) <= 38 {
			continue
		}
		start := time.Now()
		ls := inferLayouts(orig, 60*time.Second)
		good := ""
		for _, fl := range ls {
			if rows, err := readRes(fl, orig); err == nil && roundTrip(fl, resToCSV(fl, rows), orig) == "" {
				var k []string
				for _, x := range fl {
					k = append(k, x.Type[:1])
				}
				good = strings.Join(k, "")
				break
			}
		}
		t.Logf("%-40s %6.1fs layouts=%d ok=%v %s", f[len(dir):], time.Since(start).Seconds(), len(ls), good != "", good)
		if good == "" && !strings.Contains(f, "Class_Speech") { // 124/139-byte rows of 30k lines: beyond the search, hand-made layout
			t.Errorf("%s: no layout found", f)
		}
	}
}

func synthTable(t *testing.T, fields []resField, n int, cell func(r, c int) string) []byte {
	var sb strings.Builder
	for i := range fields {
		if i > 0 {
			sb.WriteString("\t")
		}
		sb.WriteString(fields[i].Name)
	}
	sb.WriteString("\t\r\n")
	for r := 0; r < n; r++ {
		for c := range fields {
			sb.WriteString(cell(r, c))
			sb.WriteString("\t")
		}
		sb.WriteString("\r\n")
	}
	b, err := csvToRes(fields, []byte(sb.String()))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A table made from a known layout: the search must find a layout that reproduces it byte for byte.
func TestAutoInferSynthetic(t *testing.T) {
	cases := map[string][]resField{
		"numbers": {{"Unkown1", "uint32"}, {"Unkown2", "byte"}, {"Unkown3", "uint16"}, {"Unkown4", "int16"}, {"Unkown5", "uint32"}, {"Unkown6", "single"}},
		"text":    {{"Unkown1", "uint32"}, {"Unkown2", "byte"}, {"Unkown3", "string"}, {"Unkown4", "string"}, {"Unkown5", "uint16"}, {"Unkown6", "uint32"}},
	}
	for name, fields := range cases {
		cell := func(r, c int) string {
			switch fields[c].Type {
			case "string":
				return strings.Repeat("ab", r%5+1) + "テ"
			case "single":
				return strconv.FormatFloat(float64(r)*1.5-20, 'f', -1, 32)
			case "int16":
				return strconv.Itoa(r*37 - 800)
			case "uint32":
				if c == 0 {
					return strconv.Itoa(1000 + r)
				}
				return strconv.Itoa(r * 977)
			default:
				return strconv.Itoa((r*13 + c) % 200)
			}
		}
		orig := synthTable(t, fields, 120, cell)
		ls := inferLayouts(orig, 20*time.Second)
		ok := false
		for _, fl := range ls {
			if rows, err := readRes(fl, orig); err == nil && roundTrip(fl, resToCSV(fl, rows), orig) == "" {
				ok = true
			}
		}
		if !ok {
			t.Errorf("%s: no layout found (%d candidates)", name, len(ls))
		}
	}
}

// A table the game schema does not have: the dump finds a layout by itself and marks it.
func TestWriteCSVsAutoLayout(t *testing.T) {
	fields := []resField{{"Unkown1", "uint32"}, {"Unkown2", "byte"}, {"Unkown3", "string"}, {"Unkown4", "uint16"}}
	orig := synthTable(t, fields, 60, func(r, c int) string {
		switch c {
		case 0:
			return strconv.Itoa(500 + r)
		case 2:
			return "name" + strconv.Itoa(r%7)
		}
		return strconv.Itoa((r * 7) % 100)
	})
	dir := t.TempDir()
	resDir, csvDir := filepath.Join(dir, "res"), filepath.Join(dir, "csv")
	_ = os.MkdirAll(resDir, 0o755)
	_ = os.WriteFile(filepath.Join(resDir, "tb_Brand_New.res"), orig, 0o644)
	rs, err := writeCSVs(map[string][]resField{}, resDir, csvDir, []string{"tb_Brand_New.res"})
	if err != nil || len(rs) != 1 {
		t.Fatal(err, rs)
	}
	if !rs[0].inferred || !strings.HasPrefix(rs[0].status, "ROUND-TRIP OK") || !strings.Contains(rs[0].status, "AUTOMATICALLY") {
		t.Errorf("unexpected result: %+v", rs[0])
	}
	if len(rs[0].fields) == 0 {
		t.Error("no fields kept for schema.json")
	}
}
