package main

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/jroedel/stewards/business/types"
)

// An .xlsx file is a zip of XML: a workbook naming its sheets, a table of
// the strings they share, and one file of rows per sheet. This reads exactly
// that much, which is what a Google Sheet's download holds: cell values,
// shared and inline strings, and numbers -- dates among them, as the day
// count Excel uses. Here rather than an xlsx library, because nothing else in
// the module reads one, and this is a command a person runs once.

// workbook is the sheets of a file, by name, as rows of cells.
type workbook struct {
	zip     *zip.Reader
	strings []string
	sheets  map[string]string // name -> path in the zip
}

func openWorkbook(r io.ReaderAt, size int64) (*workbook, error) {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("that is not an .xlsx file: %w", err)
	}

	wb := &workbook{zip: z, sheets: map[string]string{}}

	var book struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
			RID  string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
		} `xml:"sheets>sheet"`
	}

	if err := wb.decode("xl/workbook.xml", &book); err != nil {
		return nil, err
	}

	var rels struct {
		Rels []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}

	if err := wb.decode("xl/_rels/workbook.xml.rels", &rels); err != nil {
		return nil, err
	}

	targets := map[string]string{}
	for _, r := range rels.Rels {
		t := strings.TrimPrefix(r.Target, "/")
		if !strings.HasPrefix(t, "xl/") {
			t = path.Join("xl", t)
		}

		targets[r.ID] = t
	}

	for _, s := range book.Sheets {
		wb.sheets[s.Name] = targets[s.RID]
	}

	// A workbook with no shared strings has no such file.
	var shared struct {
		Items []struct {
			T    string `xml:"t"`
			Runs []struct {
				T string `xml:"t"`
			} `xml:"r"`
		} `xml:"si"`
	}

	if err := wb.decode("xl/sharedStrings.xml", &shared); err != nil && !strings.Contains(err.Error(), "not in the file") {
		return nil, err
	}

	for _, si := range shared.Items {
		var text strings.Builder

		text.WriteString(si.T)
		for _, r := range si.Runs {
			text.WriteString(r.T)
		}

		wb.strings = append(wb.strings, text.String())
	}

	return wb, nil
}

func (wb *workbook) decode(name string, v any) error {
	f, err := wb.zip.Open(name)
	if err != nil {
		return fmt.Errorf("%s is not in the file", name)
	}
	defer f.Close()

	if err := xml.NewDecoder(f).Decode(v); err != nil {
		return fmt.Errorf("reading %s: %w", name, err)
	}

	return nil
}

// rows is a sheet's rows, each as its cells' text by column, with the gaps
// of empty cells kept so a column is the same index on every row.
func (wb *workbook) rows(sheet string) ([][]string, error) {
	p, ok := wb.sheets[sheet]
	if !ok || p == "" {
		return nil, fmt.Errorf("the file has no sheet called %q", sheet)
	}

	var data struct {
		Rows []struct {
			Cells []struct {
				Ref    string `xml:"r,attr"`
				Type   string `xml:"t,attr"`
				Value  string `xml:"v"`
				Inline struct {
					T string `xml:"t"`
				} `xml:"is"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}

	if err := wb.decode(p, &data); err != nil {
		return nil, err
	}

	out := make([][]string, 0, len(data.Rows))

	for _, row := range data.Rows {
		var cells []string

		for i, c := range row.Cells {
			col := column(c.Ref)
			if col < 0 {
				col = i
			}

			for len(cells) < col {
				cells = append(cells, "")
			}

			v := c.Value

			switch c.Type {
			case "s":
				n, err := strconv.Atoi(v)
				if err != nil || n < 0 || n >= len(wb.strings) {
					return nil, fmt.Errorf("%s %s names a string the file does not have", sheet, c.Ref)
				}

				v = wb.strings[n]
			case "inlineStr":
				v = c.Inline.T
			}

			cells = append(cells, v)
		}

		out = append(out, cells)
	}

	return out, nil
}

// column is the zero-based column of a cell reference such as "AB12", or -1.
func column(ref string) int {
	col := 0
	n := 0

	for _, r := range ref {
		if r < 'A' || r > 'Z' {
			break
		}

		col = col*26 + int(r-'A'+1)
		n++
	}

	if n == 0 {
		return -1
	}

	return col - 1
}

// serialDay is a cell holding a date, as the day it names on the garden's
// clock. Sheets count days from 30 December 1899; the fraction is the time
// of day, which a day does not need.
func serialDay(cell string) (time.Time, bool) {
	f, err := strconv.ParseFloat(cell, 64)
	if err != nil || f < 1 {
		return time.Time{}, false
	}

	d := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(math.Floor(f)))

	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, types.Garden), true
}
