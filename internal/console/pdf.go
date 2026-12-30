package console

import (
	"bytes"
	"fmt"
	"strings"
)

// A minimal PDF writer for the connection details document: A4 pages,
// the standard Helvetica, Helvetica-Bold and Courier fonts (no embedding),
// text, rules and simple tables. Text is limited to printable ASCII; other
// characters are replaced.

const (
	pdfPageW  = 595.28
	pdfPageH  = 841.89
	pdfMargin = 56.0
	pdfWidth  = pdfPageW - 2*pdfMargin
)

const (
	fontRegular = "F1"
	fontBold    = "F2"
	fontMono    = "F3"
)

// helvetica holds the Helvetica advance widths (1/1000 em) for ASCII 32..126.
var helvetica = [95]int{
	278, 278, 355, 556, 556, 889, 667, 191, 333, 333, 389, 584, 278, 333, 278, 278,
	556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 278, 278, 584, 584, 584, 556,
	1015, 667, 667, 722, 722, 667, 611, 778, 722, 278, 500, 667, 556, 833, 722, 778,
	667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 278, 278, 278, 469, 556,
	333, 556, 556, 500, 556, 556, 278, 556, 556, 222, 222, 500, 222, 833, 556, 556,
	556, 556, 333, 500, 278, 556, 500, 722, 500, 500, 500, 334, 260, 334, 584,
}

func pdfClean(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 32 && r <= 126, r == '\n':
			b.WriteRune(r)
		case r == '–' || r == '—':
			b.WriteByte('-')
		case r == '→':
			b.WriteString("->")
		case r == '‘' || r == '’':
			b.WriteByte('\'')
		case r == '“' || r == '”':
			b.WriteByte('"')
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

func textWidth(font string, size float64, s string) float64 {
	if font == fontMono {
		return float64(len(s)) * 0.6 * size
	}
	w := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 32 && c <= 126 {
			w += helvetica[c-32]
		}
	}
	f := float64(w) / 1000 * size
	if font == fontBold {
		f *= 1.06 // bold runs slightly wider; enough for wrapping
	}
	return f
}

func pdfEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`)
	return r.Replace(s)
}

// wrap splits s into lines no wider than width.
func wrap(font string, size, width float64, s string) []string {
	var lines []string
	for _, para := range strings.Split(s, "\n") {
		words := strings.Fields(para)
		line := ""
		for _, w := range words {
			// A word wider than the line (a long CompID) is broken by character.
			for len(w) > 1 && textWidth(font, size, w) > width {
				if line != "" {
					lines = append(lines, line)
					line = ""
				}
				n := len(w) - 1
				for n > 1 && textWidth(font, size, w[:n]) > width {
					n--
				}
				lines = append(lines, w[:n])
				w = w[n:]
			}
			try := w
			if line != "" {
				try = line + " " + w
			}
			if line != "" && textWidth(font, size, try) > width {
				lines = append(lines, line)
				line = w
				continue
			}
			line = try
		}
		lines = append(lines, line)
	}
	return lines
}

type pdfDoc struct {
	pages  []*bytes.Buffer
	cur    *bytes.Buffer
	y      float64
	footer string
}

func newPDF(footer string) *pdfDoc {
	d := &pdfDoc{footer: pdfClean(footer)}
	d.newPage()
	return d
}

func (d *pdfDoc) newPage() {
	d.cur = &bytes.Buffer{}
	d.pages = append(d.pages, d.cur)
	d.y = pdfPageH - pdfMargin
}

// need starts a new page when less than h points are left.
func (d *pdfDoc) need(h float64) {
	if d.y-h < pdfMargin+20 {
		d.newPage()
	}
}

func (d *pdfDoc) text(x, y float64, font string, size float64, s string, gray float64) {
	fmt.Fprintf(d.cur, "BT %.3f g /%s %.1f Tf %.2f %.2f Td (%s) Tj ET\n", gray, font, size, x, y, pdfEscape(pdfClean(s)))
}

func (d *pdfDoc) rule(gray, width float64) {
	fmt.Fprintf(d.cur, "%.3f G %.2f w %.2f %.2f m %.2f %.2f l S\n", gray, width, pdfMargin, d.y, pdfMargin+pdfWidth, d.y)
}

func (d *pdfDoc) title(s, sub string) {
	d.text(pdfMargin, d.y-18, fontBold, 18, s, 0)
	d.y -= 36
	for _, l := range wrap(fontRegular, 10, pdfWidth, pdfClean(sub)) {
		d.text(pdfMargin, d.y, fontRegular, 10, l, 0.35)
		d.y -= 14
	}
	d.y -= 4
	d.rule(0, 1)
	d.y -= 22
}

func (d *pdfDoc) heading(s string) {
	d.need(110) // keep a heading with what follows
	d.y -= 6
	d.text(pdfMargin, d.y, fontBold, 12.5, s, 0)
	d.y -= 8
	d.rule(0.75, 0.5)
	d.y -= 16
}

func (d *pdfDoc) para(s string) {
	for _, l := range wrap(fontRegular, 10, pdfWidth, pdfClean(s)) {
		d.need(14)
		d.text(pdfMargin, d.y, fontRegular, 10, l, 0.1)
		d.y -= 14
	}
	d.y -= 6
}

// kv writes label: value rows, the value in Courier when mono.
func (d *pdfDoc) kv(rows [][2]string, mono bool) {
	const labelW = 170
	for _, r := range rows {
		font := fontRegular
		if mono {
			font = fontMono
		}
		lines := wrap(font, 10, pdfWidth-labelW, pdfClean(r[1]))
		d.need(float64(14 * len(lines)))
		d.text(pdfMargin, d.y, fontRegular, 10, r[0], 0.35)
		for _, l := range lines {
			d.text(pdfMargin+labelW, d.y, font, 10, l, 0)
			d.y -= 14
		}
		d.y -= 2
	}
	d.y -= 6
}

type pdfCol struct {
	title string
	width float64 // fraction of the page width
	mono  bool
}

func (d *pdfDoc) table(cols []pdfCol, rows [][]string) {
	head := func() {
		d.need(40)
		x := pdfMargin
		fmt.Fprintf(d.cur, "0.94 g %.2f %.2f %.2f %.2f re f\n", pdfMargin, d.y-6, pdfWidth, 18.0)
		for _, c := range cols {
			d.text(x+4, d.y, fontBold, 9, c.title, 0.15)
			x += c.width * pdfWidth
		}
		d.y -= 20
	}
	head()
	for _, r := range rows {
		var cells [][]string
		h := 1
		for i, c := range cols {
			font, size := fontRegular, 9.5
			if c.mono {
				font, size = fontMono, 8.5
			}
			v := ""
			if i < len(r) {
				v = pdfClean(r[i])
			}
			l := wrap(font, size, c.width*pdfWidth-8, v)
			if len(l) > h {
				h = len(l)
			}
			cells = append(cells, l)
		}
		if d.y-float64(13*h) < pdfMargin+20 {
			d.newPage()
			head()
		}
		x := pdfMargin
		for i, c := range cols {
			font, size := fontRegular, 9.5
			if c.mono {
				font, size = fontMono, 8.5
			}
			for j, l := range cells[i] {
				d.text(x+4, d.y-float64(13*j), font, size, l, 0)
			}
			x += c.width * pdfWidth
		}
		d.y -= float64(13*h) + 1
		d.rule(0.85, 0.4)
		d.y -= 12
	}
	d.y -= 8
}

// bytes assembles the PDF file, adding "Page n of N" and the footer.
func (d *pdfDoc) bytes() []byte {
	var out bytes.Buffer
	var offs []int
	obj := func(body string) {
		offs = append(offs, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", len(offs), body)
	}
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	n := len(d.pages)
	// 1 catalog, 2 pages, 3-5 fonts, then page + content pairs.
	obj("<< /Type /Catalog /Pages 2 0 R >>")
	kids := make([]string, n)
	for i := range d.pages {
		kids[i] = fmt.Sprintf("%d 0 R", 6+2*i)
	}
	obj(fmt.Sprintf("<< /Type /Pages /Count %d /Kids [%s] >>", n, strings.Join(kids, " ")))
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Courier /Encoding /WinAnsiEncoding >>")
	for i, p := range d.pages {
		var c bytes.Buffer
		c.Write(p.Bytes())
		foot := fmt.Sprintf("Page %d of %d", i+1, n)
		fmt.Fprintf(&c, "BT 0.45 g /F1 8 Tf %.2f %.2f Td (%s) Tj ET\n", pdfMargin, pdfMargin-20, pdfEscape(d.footer))
		fmt.Fprintf(&c, "BT 0.45 g /F1 8 Tf %.2f %.2f Td (%s) Tj ET\n", pdfMargin+pdfWidth-textWidth(fontRegular, 8, foot), pdfMargin-20, foot)
		obj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /Font << /F1 3 0 R /F2 4 0 R /F3 5 0 R >> >> /Contents %d 0 R >>",
			pdfPageW, pdfPageH, 7+2*i))
		obj(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", c.Len(), c.String()))
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(offs)+1)
	for _, o := range offs {
		fmt.Fprintf(&out, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offs)+1, xref)
	return out.Bytes()
}
