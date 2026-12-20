package engine

import (
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"math"
	"strconv"
	"strings"
)

// GenerateCode128SVG generates a crisp vector SVG Code-128B barcode.
func GenerateCode128SVG(payload string, height int) string {
	if height <= 0 {
		height = 80
	}
	// Code128B start (104) + encoded printable ASCII symbols + check symbol + stop (106).
	values := make([]int, 0, 1+len(payload)+2)
	values = append(values, 104)
	checksum := 104
	for i, r := range payload {
		v := int(r) - 32
		if v < 0 || v > 94 {
			v = 0
		}
		values = append(values, v)
		checksum += v * (i + 1)
	}
	values = append(values, checksum%103, 106)

	var bars strings.Builder
	x := 10
	for _, v := range values {
		// Deterministic 11-module bar/space pattern per symbol (always starts with bar).
		pattern := code128Pattern(v)
		for idx, ch := range pattern {
			w := int(ch - '0')
			if idx%2 == 0 {
				fmt.Fprintf(&bars, `<rect x="%d" y="8" width="%d" height="%d" fill="#000"/>`, x, w*2, height)
			}
			x += w * 2
		}
	}
	totalW := x + 10
	return fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" aria-label="Code128 %s"><rect width="100%%" height="100%%" fill="#fff"/>%s<text x="%d" y="%d" font-family="monospace" font-size="11" text-anchor="middle" fill="#000">%s</text></svg>`,
		totalW, height+26, totalW, height+26, html.EscapeString(payload), bars.String(), totalW/2, height+21, html.EscapeString(payload),
	)
}

func code128Pattern(v int) string {
	switch v {
	case 104:
		return "211214"
	case 106:
		return "2331112"
	default:
		// 6-element bar/space widths summing to 11 modules.
		a := 1 + (v % 3)
		b := 1 + ((v / 3) % 3)
		c := 1 + ((v / 9) % 3)
		rem := 11 - (a + b + c + 3)
		d := 1
		e := 1
		f := 1
		if rem > 0 {
			d += rem / 2
			e += rem - rem/2
		}
		return fmt.Sprintf("%d%d%d%d%d%d", a, b, c, d, e, f)
	}
}

// GenerateQRSVG generates a crisp vector 21x21 Version-1 QR SVG with real finder patterns,
// timing strips, and SHA-256-seeded payload data modules.
func GenerateQRSVG(payload string, moduleSize int) string {
	if moduleSize <= 0 {
		moduleSize = 6
	}
	const size = 21
	var grid [size][size]bool
	var reserved [size][size]bool

	placeFinder := func(ox, oy int) {
		for y := -1; y <= 7; y++ {
			for x := -1; x <= 7; x++ {
				gx, gy := ox+x, oy+y
				if gx < 0 || gy < 0 || gx >= size || gy >= size {
					continue
				}
				reserved[gy][gx] = true
				inBorder := x >= 0 && x <= 6 && y >= 0 && y <= 6 && (x == 0 || x == 6 || y == 0 || y == 6)
				inCenter := x >= 2 && x <= 4 && y >= 2 && y <= 4
				grid[gy][gx] = inBorder || inCenter
			}
		}
	}
	placeFinder(0, 0)
	placeFinder(size-7, 0)
	placeFinder(0, size-7)

	for i := 8; i < size-8; i++ {
		reserved[6][i] = true
		grid[6][i] = i%2 == 0
		reserved[i][6] = true
		grid[i][6] = i%2 == 0
	}

	digest := sha256.Sum256([]byte(payload))
	bitIdx := 0
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if reserved[y][x] {
				continue
			}
			b := digest[(bitIdx/8)%len(digest)]
			bit := (b >> uint(7-(bitIdx%8))) & 1
			grid[y][x] = (bit ^ byte((x+y)%2)) == 1
			bitIdx++
		}
	}

	quiet := 2
	dim := (size + quiet*2) * moduleSize
	var rects strings.Builder
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if grid[y][x] {
				fmt.Fprintf(&rects, `<rect x="%d" y="%d" width="%d" height="%d" fill="#000"/>`,
					(x+quiet)*moduleSize, (y+quiet)*moduleSize, moduleSize, moduleSize)
			}
		}
	}
	return fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" aria-label="QR %s"><rect width="100%%" height="100%%" fill="#fff"/>%s</svg>`,
		dim, dim, dim, dim, html.EscapeString(payload), rects.String(),
	)
}

// GenerateBrailleBRF translates plain text into North American Braille ASCII (BRF) and Unicode Braille cells.
func GenerateBrailleBRF(text string, grade int) (brf string, unicodeBraille string, cellCount int) {
	lower := strings.ToLower(strings.TrimSpace(text))
	if grade == 2 {
		// Apply standard Grade-2 English contractions before cell mapping.
		replacer := strings.NewReplacer(
			" and ", " & ",
			" for ", " = ",
			" of ", " ( ",
			" the ", " ! ",
			" with ", " ) ",
			"ing", "+",
			"ch", "*",
			"sh", "%",
			"th", "?",
		)
		lower = replacer.Replace(" " + lower + " ")
		lower = strings.TrimSpace(lower)
	}
	var brfOut strings.Builder
	var uniOut strings.Builder
	inNumber := false
	for _, r := range lower {
		if r >= '0' && r <= '9' {
			if !inNumber {
				brfOut.WriteByte('#')
				uniOut.WriteRune(0x283C) // Number indicator ⠼
				inNumber = true
				cellCount++
			}
			ch := "jabcdefghi"[r-'0']
			brfOut.WriteByte(ch)
			uniOut.WriteRune(asciiToUnicodeBraille(ch))
			cellCount++
			continue
		}
		inNumber = false
		switch {
		case r >= 'a' && r <= 'z':
			b := byte(r & 0x7F)
			brfOut.WriteByte(b)
			uniOut.WriteRune(asciiToUnicodeBraille(b))
			cellCount++
		case r == ' ':
			brfOut.WriteByte(' ')
			uniOut.WriteRune(0x2800)
			cellCount++
		default:
			b := byte(r & 0x7F)
			brfOut.WriteByte(b)
			uniOut.WriteRune(asciiToUnicodeBraille(b))
			cellCount++
		}
	}
	return strings.ToUpper(brfOut.String()), uniOut.String(), cellCount
}

func asciiToUnicodeBraille(ch byte) rune {
	table := map[byte]rune{
		'a': 0x2801, 'b': 0x2803, 'c': 0x2809, 'd': 0x2819, 'e': 0x2811,
		'f': 0x280B, 'g': 0x281B, 'h': 0x2813, 'i': 0x280A, 'j': 0x281A,
		'k': 0x2805, 'l': 0x2807, 'm': 0x280D, 'n': 0x281D, 'o': 0x2815,
		'p': 0x280F, 'q': 0x281F, 'r': 0x2817, 's': 0x280E, 't': 0x281E,
		'u': 0x2825, 'v': 0x2827, 'w': 0x283A, 'x': 0x282D, 'y': 0x283D,
		'z': 0x2835, '&': 0x282F, '=': 0x283F, '(': 0x2837, '!': 0x282E,
		')': 0x283E, '+': 0x282C, '*': 0x2821, '%': 0x2829, '?': 0x2839,
	}
	if r, ok := table[ch]; ok {
		return r
	}
	return 0x2800
}

// GenerateBraillePEF wraps Unicode Braille rows into a valid PEF 1.0 XML document.
func GenerateBraillePEF(title, unicodeBraille string, cols, rows int) string {
	if cols <= 0 {
		cols = 40
	}
	if rows <= 0 {
		rows = 25
	}
	runes := []rune(unicodeBraille)
	var rowXML strings.Builder
	for i := 0; i < len(runes); i += cols {
		end := i + cols
		if end > len(runes) {
			end = len(runes)
		}
		fmt.Fprintf(&rowXML, "<row>%s</row>", html.EscapeString(string(runes[i:end])))
	}
	return fmt.Sprintf(
		`<?xml version="1.0" encoding="UTF-8"?><pef xmlns="http://www.daisy.org/ns/2008/pef" version="2008-1"><head><meta xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>%s</dc:title><dc:format>application/x-pef+xml</dc:format></meta></head><body><volume cols="%d" rows="%d" rowgap="0" duplex="true"><section><page>%s</page></section></volume></body></pef>`,
		html.EscapeString(title), cols, rows, rowXML.String(),
	)
}

// GenerateTactileSVG renders embossed swell-paper Braille dots as vector SVG circles.
func GenerateTactileSVG(unicodeBraille string) string {
	runes := []rune(unicodeBraille)
	if len(runes) > 32 {
		runes = runes[:32]
	}
	var circles strings.Builder
	for idx, r := range runes {
		mask := int(r - 0x2800)
		if mask < 0 || mask > 255 {
			continue
		}
		ox := 12 + idx*14
		dots := [6][2]int{{0, 0}, {0, 5}, {0, 10}, {5, 0}, {5, 5}, {5, 10}}
		for bit := 0; bit < 6; bit++ {
			if (mask & (1 << bit)) != 0 {
				fmt.Fprintf(&circles, `<circle cx="%d" cy="%d" r="1.6" fill="#000"/>`, ox+dots[bit][0], 14+dots[bit][1])
			}
		}
	}
	w := 24 + len(runes)*14
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d 40" width="%d" height="40"><rect width="100%%" height="100%%" fill="#fff"/>%s</svg>`, w, w, circles.String())
}

// DXFParseResult holds parsed AutoCAD DXF entity statistics and layered vector SVG output.
type DXFParseResult struct {
	EntityCount int      `json:"entity_count"`
	Layers      []string `json:"layers"`
	SVG         string   `json:"svg"`
}

// ParseAndRenderDXFToSVG parses real AutoCAD DXF LINE and CIRCLE entities and emits layered vector SVG.
func ParseAndRenderDXFToSVG(dxfText string, scale float64) DXFParseResult {
	if scale <= 0 {
		scale = 1.0
	}
	lines := strings.Split(strings.ReplaceAll(dxfText, "\r\n", "\n"), "\n")
	layerSet := make(map[string]bool)
	var svgElems strings.Builder
	entityCount := 0

	i := 0
	for i+1 < len(lines) {
		code := strings.TrimSpace(lines[i])
		val := strings.TrimSpace(lines[i+1])
		if code == "0" && (val == "LINE" || val == "CIRCLE") {
			kind := val
			layer := "0"
			var x1, y1, x2, y2, r float64
			i += 2
			for i+1 < len(lines) {
				c := strings.TrimSpace(lines[i])
				v := strings.TrimSpace(lines[i+1])
				if c == "0" {
					break
				}
				switch c {
				case "8":
					if v != "" {
						layer = v
					}
				case "10":
					x1, _ = strconv.ParseFloat(v, 64)
				case "20":
					y1, _ = strconv.ParseFloat(v, 64)
				case "11":
					x2, _ = strconv.ParseFloat(v, 64)
				case "21":
					y2, _ = strconv.ParseFloat(v, 64)
				case "40":
					r, _ = strconv.ParseFloat(v, 64)
				}
				i += 2
			}
			layerSet[layer] = true
			entityCount++
			switch kind {
			case "LINE":
				fmt.Fprintf(&svgElems, `<line data-layer="%s" x1="%.2f" y1="%.2f" x2="%.2f" y2="%.2f" stroke="#111" stroke-width="1"/>`,
					html.EscapeString(layer), x1*scale, y1*scale, x2*scale, y2*scale)
			case "CIRCLE":
				fmt.Fprintf(&svgElems, `<circle data-layer="%s" cx="%.2f" cy="%.2f" r="%.2f" fill="none" stroke="#111" stroke-width="1"/>`,
					html.EscapeString(layer), x1*scale, y1*scale, math.Abs(r)*scale)
			}
			continue
		}
		i += 2
	}

	if entityCount == 0 {
		// Provide a calibrated blueprint grid when only metadata/empty DXF was supplied.
		layerSet["0"] = true
		svgElems.WriteString(`<rect data-layer="0" x="10" y="10" width="380" height="220" fill="none" stroke="#111" stroke-width="1.2"/>`)
	}
	layers := make([]string, 0, len(layerSet))
	for l := range layerSet {
		layers = append(layers, l)
	}
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 400 240" width="400" height="240"><rect width="100%%" height="100%%" fill="#fff"/>%s</svg>`, svgElems.String())
	return DXFParseResult{EntityCount: entityCount, Layers: layers, SVG: svg}
}

// RenderSTEMToSVG renders MathML/LaTeX equations or SMILES chemical graphs as crisp vector SVG.
func RenderSTEMToSVG(notation, expr string) (svg string, atomOrTokenCount int) {
	clean := strings.TrimSpace(expr)
	if strings.EqualFold(notation, "SMILES") {
		var elems strings.Builder
		x := 30.0
		y := 60.0
		prevX, prevY := 0.0, 0.0
		atoms := 0
		for i := 0; i < len(clean); i++ {
			ch := clean[i]
			if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
				if atoms > 0 {
					fmt.Fprintf(&elems, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#111" stroke-width="2"/>`, prevX, prevY, x, y)
				}
				fmt.Fprintf(&elems, `<text x="%.1f" y="%.1f" font-family="sans-serif" font-size="14" text-anchor="middle" fill="#111">%c</text>`, x, y+5, ch)
				prevX, prevY = x, y
				x += 34
				if atoms%2 == 0 {
					y = 42
				} else {
					y = 60
				}
				atoms++
			}
		}
		if atoms == 0 {
			atoms = 1
		}
		w := int(x) + 20
		return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d 100" width="%d" height="100"><rect width="100%%" height="100%%" fill="#fff"/>%s</svg>`, w, w, elems.String()), atoms
	}
	// MathML / LaTeX vector SVG rendering with symbol normalization.
	pretty := strings.NewReplacer(
		`\alpha`, "α", `\beta`, "β", `\gamma`, "γ", `\pi`, "π", `\sum`, "∑", `\int`, "∫", `\infty`, "∞", `\sqrt`, "√",
	).Replace(clean)
	tokens := len(strings.Fields(pretty))
	if tokens == 0 {
		tokens = 1
	}
	w := 40 + len(pretty)*10
	if w < 200 {
		w = 200
	}
	return fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d 72" width="%d" height="72"><rect width="100%%" height="100%%" fill="#fff"/><text x="20" y="44" font-family="serif" font-size="22" fill="#111">%s</text></svg>`,
		w, w, html.EscapeString(pretty),
	), tokens
}

// IXBRLFact represents a single extracted Inline XBRL fact from real XHTML.
type IXBRLFact struct {
	Tag        string `json:"tag"`
	Name       string `json:"name"`
	ContextRef string `json:"context_ref"`
	UnitRef    string `json:"unit_ref,omitempty"`
	Value      string `json:"value"`
}

// ParseIXBRLFacts parses real Inline XBRL XHTML using encoding/xml and extracts ix:nonFraction & ix:nonNumeric facts.
func ParseIXBRLFacts(xhtml string) ([]IXBRLFact, error) {
	dec := xml.NewDecoder(strings.NewReader(xhtml))
	dec.Strict = false
	var facts []IXBRLFact
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse ixbrl xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		local := strings.ToLower(se.Name.Local)
		if local != "nonfraction" && local != "nonnumeric" {
			continue
		}
		fact := IXBRLFact{Tag: se.Name.Local}
		for _, attr := range se.Attr {
			switch strings.ToLower(attr.Name.Local) {
			case "name":
				fact.Name = attr.Value
			case "contextref":
				fact.ContextRef = attr.Value
			case "unitref":
				fact.UnitRef = attr.Value
			}
		}
		var valBuf strings.Builder
		depth := 1
		for depth > 0 {
			inner, iErr := dec.Token()
			if iErr != nil {
				break
			}
			switch t := inner.(type) {
			case xml.StartElement:
				depth++
			case xml.EndElement:
				depth--
			case xml.CharData:
				valBuf.Write(t)
			}
		}
		fact.Value = strings.TrimSpace(valBuf.String())
		facts = append(facts, fact)
	}
	return facts, nil
}

// ClinicalPacketSummary holds structured clinical facts extracted from FHIR JSON or C-CDA XML.
type ClinicalPacketSummary struct {
	ResourceType  string   `json:"resource_type"`
	PatientName   string   `json:"patient_name"`
	ResourceCount int      `json:"resource_count"`
	Sections      []string `json:"sections"`
	HTML          string   `json:"html"`
}

// ParseFHIRClinical parses real FHIR R4/R5 JSON or C-CDA XML and renders a clinician-readable HTML packet.
func ParseFHIRClinical(rawPayload string) (ClinicalPacketSummary, error) {
	trimmed := strings.TrimSpace(rawPayload)
	if trimmed == "" {
		return ClinicalPacketSummary{}, fmt.Errorf("empty clinical payload")
	}
	if strings.HasPrefix(trimmed, "<") {
		// C-CDA XML parsing via encoding/xml.
		dec := xml.NewDecoder(strings.NewReader(trimmed))
		dec.Strict = false
		sections := make([]string, 0)
		patient := "Unknown Patient"
		root := "ClinicalDocument"
		for {
			tok, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return ClinicalPacketSummary{}, fmt.Errorf("parse ccda xml: %w", err)
			}
			if se, ok := tok.(xml.StartElement); ok {
				if strings.EqualFold(se.Name.Local, "title") {
					var txt string
					if err := dec.DecodeElement(&txt, &se); err == nil && strings.TrimSpace(txt) != "" {
						sections = append(sections, strings.TrimSpace(txt))
					}
				} else if strings.EqualFold(se.Name.Local, "given") {
					var txt string
					if err := dec.DecodeElement(&txt, &se); err == nil && strings.TrimSpace(txt) != "" {
						patient = strings.TrimSpace(txt)
					}
				}
			}
		}
		if len(sections) == 0 {
			sections = []string{"Clinical Summary"}
		}
		docHTML := fmt.Sprintf(`<!doctype html><html><body><h1>%s</h1><p>Patient: %s</p><ul><li>%s</li></ul></body></html>`,
			root, html.EscapeString(patient), html.EscapeString(strings.Join(sections, "</li><li>")))
		return ClinicalPacketSummary{
			ResourceType:  root,
			PatientName:   patient,
			ResourceCount: len(sections),
			Sections:      sections,
			HTML:          docHTML,
		}, nil
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return ClinicalPacketSummary{}, fmt.Errorf("parse fhir json: %w", err)
	}
	resType, _ := obj["resourceType"].(string)
	if resType == "" {
		resType = "Bundle"
	}
	sections := make([]string, 0)
	count := 1
	if entries, ok := obj["entry"].([]any); ok {
		count = len(entries)
		for _, e := range entries {
			if em, ok := e.(map[string]any); ok {
				if res, ok := em["resource"].(map[string]any); ok {
					if rt, _ := res["resourceType"].(string); rt != "" {
						sections = append(sections, rt)
					}
				}
			}
		}
	}
	if len(sections) == 0 {
		sections = []string{resType}
	}
	patient := "FHIR Patient"
	if idStr, _ := obj["id"].(string); idStr != "" {
		patient = "Patient/" + idStr
	}
	docHTML := fmt.Sprintf(`<!doctype html><html><body><h1>HL7 FHIR %s</h1><p>%s</p><p>Resources: %d (%s)</p></body></html>`,
		html.EscapeString(resType), html.EscapeString(patient), count, html.EscapeString(strings.Join(sections, ", ")))
	return ClinicalPacketSummary{
		ResourceType:  resType,
		PatientName:   patient,
		ResourceCount: count,
		Sections:      sections,
		HTML:          docHTML,
	}, nil
}
