package compliance

import (
	"context"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/intconv"
)

// validateTableContainment checks PDF/UA table containment rules.
func validateTableContainment(state *walkState, typeName ast.PdfName, parentType ast.PdfName) {
	switch typeName {
	case "TR":
		// TR must be inside Table, THead, TBody, or TFoot.
		switch parentType {
		case "Table", "THead", "TBody", "TFoot":
			// OK
		default:
			if parentType != "" {
				// §7.2 t4: TR parent must be Table/THead/TBody/TFoot.
				*state.results = append(*state.results,
					failf(Rule_14289_1_7_2_t04, "TR inside %s", parentType)...)
			}
		}
	case "THead":
		// §7.2 t5: THead must be inside Table.
		if parentType != "Table" && parentType != "" {
			*state.results = append(*state.results,
				failf(Rule_14289_1_7_2_t05, "THead inside %s", parentType)...)
		}
	case "TBody":
		// §7.2 t6: TBody must be inside Table.
		if parentType != "Table" && parentType != "" {
			*state.results = append(*state.results,
				failf(Rule_14289_1_7_2_t06, "TBody inside %s", parentType)...)
		}
	case "TFoot":
		// §7.2 t7: TFoot must be inside Table.
		if parentType != "Table" && parentType != "" {
			*state.results = append(*state.results,
				failf(Rule_14289_1_7_2_t07, "TFoot inside %s", parentType)...)
		}
	case "TD", "TH":
		// §7.2 t8 (TH) / t9 (TD): cell parent must be TR.
		if parentType != "TR" && parentType != "" {
			rule := Rule_14289_1_7_2_t09
			if typeName == "TH" {
				rule = Rule_14289_1_7_2_t08
			}
			*state.results = append(*state.results,
				failf(rule, "%s inside %s instead of TR", typeName, parentType)...)
		}
	}
}

// tableSectionChildRule selects the "section may contain only TR" rule by table
// section type: PDF/UA-1 §7.2 t36 (THead), t37 (TBody), t38 (TFoot).
func tableSectionChildRule(parentType ast.PdfName) Rule {
	switch parentType {
	case "THead":
		return Rule_14289_1_7_2_t36
	case "TBody":
		return Rule_14289_1_7_2_t37
	case "TFoot":
		return Rule_14289_1_7_2_t38
	}
	return Rule{}
}

// validateTableColumnConsistency checks that all TR rows in a Table have the
// same number of columns, accounting for ColSpan attributes on TD/TH cells
// (PDF/UA-1 §7.2 t43, PDF/UA-2 §8.2.5.26 t3/t4), and reports whether the
// table is column-regular. Header determination (t5/t6) assumes a rectangular
// grid, so an irregular table makes the positional header model meaningless.
// It returns false when it fires a regularity violation so the caller skips
// header determination.
func validateTableColumnConsistency(ctx context.Context, state *walkState, tableElem ast.PdfDict) bool {
	rows := collectTableRows(ctx, state, tableElem)
	if len(rows) < 2 {
		return true
	}

	// Under PDF/UA-2 a /RowSpan reaching past the last row of its THead, TBody
	// or TFoot is a row-span defect rather than a column-count one: ISO 14289-2,
	// 8.2.5.26 t2 requires the groupings those sections form to be regular.
	// Carrying such a span into the next section would widen its first row and
	// report the column rule instead, which is the wrong test of the clause.
	// PDF/UA-1 draws no section boundary here and reports its column rule §7.2
	// t42 for the same table, which is measured rather than assumed, so the
	// whole branch is scoped to PDF/UA-2.
	if state.profile == "PDF/UA-2" {
		if row, ok := rowSpanCrossingSection(ctx, state, tableElem, rows); ok {
			*state.results = append(*state.results,
				failf(Rule_14289_2_8_2_5_26_t02,
					"Table row %d has a RowSpan reaching past the end of its section", row+1)...)
			return false
		}
	}

	// Build effective column count per row using a proper grid model.
	// RowSpan causes a cell to occupy column positions in subsequent rows.
	// Columns "occupied" by RowSpan carry-over affect effective counts.
	effectiveCols := computeEffectiveColumns(ctx, state, rows)
	if len(effectiveCols) < 2 || effectiveCols[0] == 0 {
		return true
	}

	// The first row's column count defines the table width. Split the
	// violation by direction: a row WIDER than the first means a column span
	// overflows the grid, which fires the overflow rule; a NARROWER or empty
	// row leaves grid cells unfilled, which fires the gap rule. Overflow is
	// reported first because a span exceeding the grid is detectable during
	// cell placement, before the trailing empty-cell scan.
	n0 := effectiveCols[0]
	widerRow, narrowerRow := -1, -1
	for i := 1; i < len(effectiveCols); i++ {
		if effectiveCols[i] > n0 && widerRow < 0 {
			widerRow = i
		}
		if effectiveCols[i] < n0 && narrowerRow < 0 {
			narrowerRow = i
		}
	}
	if widerRow < 0 && narrowerRow < 0 {
		// Every row the table declares agrees on its column count, but a
		// /RowSpan may still reach past the last one. Those rows exist in the
		// grid without a TR to declare them, so comparing declared rows cannot
		// see the defect at all.
		return !reportRowSpanOverrun(ctx, state, rows)
	}
	wider := widerRow >= 0
	row := narrowerRow
	if wider {
		row = widerRow
	}
	rule := tableColumnRule(state.profile, wider)
	*state.results = append(*state.results,
		failf(rule, "Table row 1 has %d columns, row %d has %d columns",
			n0, row+1, effectiveCols[row])...)
	return false
}

// rowSpanCrossingSection reports the first row holding a cell whose /RowSpan
// reaches past the last row of the THead, TBody or TFoot it belongs to. Rows
// placed directly under the Table belong to no section and are exempt, since
// there is no grouping for the span to escape.
func rowSpanCrossingSection(ctx context.Context, state *walkState, tableElem ast.PdfDict, rows []ast.PdfDict) (int, bool) {
	ends := tableSectionRowEnds(ctx, state, tableElem)
	if len(ends) == 0 {
		return 0, false
	}
	for ri, row := range rows {
		if ctx.Err() != nil {
			return 0, false
		}
		end, sectioned := ends[ri]
		if !sectioned {
			continue
		}
		for _, cell := range resolveRowCells(ctx, state, row) {
			if rs := cellRowSpan(ctx, state, cell); rs > 1 && ri+rs-1 > end {
				return ri, true
			}
		}
	}
	return 0, false
}

// tableSectionRowEnds maps each row index that sits inside a THead, TBody or
// TFoot to the last row index of that section. Rows directly under the Table
// are absent from the map. The row order matches [collectTableRows], which
// walks the same children in the same order.
func tableSectionRowEnds(ctx context.Context, state *walkState, tableElem ast.PdfDict) map[int]int {
	ends := make(map[int]int)
	index := 0
	for _, kid := range tableKids(ctx, state, tableElem) {
		switch kid.key {
		case "TR":
			index++
		case "THead", "TBody", "TFoot":
			n := len(sectionRows(ctx, state, kid.elem))
			if n == 0 {
				continue
			}
			last := index + n - 1
			for i := index; i <= last; i++ {
				ends[i] = last
			}
			index = last + 1
		}
	}
	return ends
}

// computeEffectiveColumns builds the effective column count for each row,
// accounting for both ColSpan and RowSpan. Uses a grid model where
// carry[col] tracks how many additional rows a column position is occupied.
func computeEffectiveColumns(ctx context.Context, state *walkState, rows []ast.PdfDict) []int {
	result := make([]int, len(rows))
	// carry[col] = remaining rows this column is occupied by a previous RowSpan.
	carry := make(map[int]int)

	for ri, row := range rows {
		colPos := 0 // Current column position in the grid.

		cells := resolveRowCells(ctx, state, row)

		for _, cell := range cells {
			// Skip columns occupied by RowSpan from previous rows.
			for carry[colPos] > 0 {
				colPos++
			}

			cs := cellColSpan(ctx, state, cell)
			rs := cellRowSpan(ctx, state, cell)

			// This cell occupies colPos..colPos+cs-1. Set carry to rs
			// (not rs-1) because the end-of-row decrement will subtract 1.
			if rs > 1 {
				for c := range cs {
					carry[colPos+c] = rs
				}
			}
			colPos += cs
		}

		// Count remaining carried columns after all explicit cells.
		for carry[colPos] > 0 {
			colPos++
		}

		result[ri] = colPos

		// Decrement carry counters for next row.
		for k, v := range carry {
			if v <= 1 {
				delete(carry, k)
			} else {
				carry[k] = v - 1
			}
		}
	}
	return result
}

// tableKid is a structure element kid together with its standard type.
type tableKid struct {
	elem ast.PdfDict
	key  string
}

// tableKids returns an element's structure element kids with the standard
// types a table is read by. veraPDF reads rows and cells this way
// (GFSETable.getTR): the /RoleMap applies first (ISO 32000-2:2020, 14.8.6), as
// [iso32005Key] applies it, and a Div, Part, or NonStruct kid contributes its
// own kids in its place, as getStructuralSignificanceChildren does.
//
// # Corpus evidence
//
//   - govdocs thread_100_100945.pdf: holds its rows in TableHead and TableBody
//     elements its role map maps to THead and TBody.
func tableKids(ctx context.Context, state *walkState, elem ast.PdfDict) []tableKid {
	return tableKidsAt(ctx, state, elem, 0, make(map[int]bool))
}

// tableKidsAt is [tableKids] carrying the pass-through nesting depth, and in
// expanded the wrappers and /K arrays it has expanded, each once, as
// [iso32005KidsAt] expands them.
func tableKidsAt(ctx context.Context, state *walkState, elem ast.PdfDict, depth int, expanded map[int]bool) []tableKid {
	if ctx.Err() != nil {
		return nil
	}
	kObj, ok := elem["K"]
	if !ok {
		return nil
	}
	items, err := document.ResolveArray(ctx, state.doc, kObj)
	if err != nil {
		items = ast.PdfArray{kObj}
	} else if document.VisitedBefore(kObj, expanded) {
		return nil
	}
	var kids []tableKid
	for _, item := range items {
		d, derr := document.ResolveDict(ctx, state.doc, item)
		if derr != nil || d == nil {
			continue
		}
		s, serr := document.ResolveName(ctx, state.doc, d["S"])
		if serr != nil || s == "" {
			continue
		}
		key := iso32005Key(ctx, state, d, s)
		if iso32005PassThroughTypes[key] {
			if depth < maxISO32005PassThroughDepth && !document.VisitedBefore(item, expanded) {
				kids = append(kids, tableKidsAt(ctx, state, d, depth+1, expanded)...)
			}
			continue
		}
		kids = append(kids, tableKid{elem: d, key: key})
	}
	return kids
}

// resolveRowCells extracts the TD and TH cells of a TR element.
func resolveRowCells(ctx context.Context, state *walkState, tr ast.PdfDict) []ast.PdfDict {
	var cells []ast.PdfDict
	for _, kid := range tableKids(ctx, state, tr) {
		if kid.key == "TD" || kid.key == "TH" {
			cells = append(cells, kid.elem)
		}
	}
	return cells
}

// collectTableRows extracts the TR elements of a Table: those directly under
// it and those one level down in a THead, TBody, or TFoot, which is where
// veraPDF looks for them.
func collectTableRows(ctx context.Context, state *walkState, tableElem ast.PdfDict) []ast.PdfDict {
	var rows []ast.PdfDict
	for _, kid := range tableKids(ctx, state, tableElem) {
		switch kid.key {
		case "TR":
			rows = append(rows, kid.elem)
		case "THead", "TBody", "TFoot":
			rows = append(rows, sectionRows(ctx, state, kid.elem)...)
		}
	}
	return rows
}

// sectionRows returns the TR elements of a THead, TBody, or TFoot.
func sectionRows(ctx context.Context, state *walkState, section ast.PdfDict) []ast.PdfDict {
	var rows []ast.PdfDict
	for _, kid := range tableKids(ctx, state, section) {
		if kid.key == "TR" {
			rows = append(rows, kid.elem)
		}
	}
	return rows
}

// cellColSpan returns the ColSpan value for a TD/TH cell (default 1).
//
// A cell states a span in its own /A attributes or through the classes its /C
// names (ISO 32000-1, 14.7.5.2). Reading only /A miscounts a row whose span
// comes from a class and reports a regular table as irregular. /A keeps
// precedence; /C is consulted only when /A names no span.
//
// # Corpus evidence
//
//   - pdfjs bug1997343: uses the class form. Its row-1 header carries
//     /C [/TH-col /colspan-2] with the ClassMap defining /colspan-2 as
//     << /O /Table /ColSpan 2 >>, and reading only /A counted that row as one
//     column against two in every other row and reported a regular table as
//     irregular.
func cellColSpan(ctx context.Context, state *walkState, cell ast.PdfDict) int {
	return cellSpan(ctx, state, cell, "ColSpan")
}

// cellSpan returns the value a TD/TH cell states for a span attribute, 1 when
// it states none. /ColSpan and /RowSpan are read the same way and differ only
// in the key, so they share this; keeping two copies tripped the duplication
// linter and would have let the two paths drift apart.
func cellSpan(ctx context.Context, state *walkState, cell ast.PdfDict, key ast.PdfName) int {
	doc := state.doc
	// The span is in the cell's attribute dict /A or table attribute array.
	aObj := cell["A"]
	if aObj == nil {
		return cellClassSpan(ctx, state, cell, key)
	}
	// /A can be a dict or array of dicts.
	aDict, err := document.ResolveDict(ctx, doc, aObj)
	if err == nil && aDict != nil {
		if v, _ := document.ResolveInt(ctx, doc, aDict[key]); v > 0 {
			return intconv.Clamp(v)
		}
		return cellClassSpan(ctx, state, cell, key)
	}
	aArr, err := document.ResolveArray(ctx, doc, aObj)
	if err != nil {
		return cellClassSpan(ctx, state, cell, key)
	}
	for _, item := range aArr {
		d, _ := document.ResolveDict(ctx, doc, item)
		if d == nil {
			continue
		}
		if v, _ := document.ResolveInt(ctx, doc, d[key]); v > 0 {
			return intconv.Clamp(v)
		}
	}
	return cellClassSpan(ctx, state, cell, key)
}

// cellClassSpan reads a span attribute from the classes a cell's /C names,
// returning 1 when none states one. The /Table owner is required here, matching
// [classAttributeName]; the /A path above stays deliberately lenient about /O
// because that leniency predates this and its population is unmeasured.
func cellClassSpan(ctx context.Context, state *walkState, cell ast.PdfDict, key ast.PdfName) int {
	if v, ok := classAttributeInt(ctx, state, cell["C"], "Table", key); ok {
		return v
	}
	return 1
}

// cellRowSpan returns the RowSpan value for a TD/TH cell (default 1). It reads
// /A first and then the classes /C names, for the reason [cellColSpan] records.
func cellRowSpan(ctx context.Context, state *walkState, cell ast.PdfDict) int {
	return cellSpan(ctx, state, cell, "RowSpan")
}

// tableColumnRule selects the irregular-table rule by profile and direction.
// A row wider than the first fires the overflow variant (ISO 14289-2
// §8.2.5.26 t03 / ISO 14289-1 §7.2 t42); a narrower or empty row fires the
// gap variant (t04 / t43).
func tableColumnRule(profile string, wider bool) Rule {
	if profile == "PDF/UA-2" {
		if wider {
			return Rule_14289_2_8_2_5_26_t03
		}
		return Rule_14289_2_8_2_5_26_t04
	}
	if wider {
		return Rule_14289_1_7_2_t42
	}
	return Rule_14289_1_7_2_t43
}

// validateTableChildren checks Table children containment. Split from
// [validateTableContainment] for readability.
func validateTableChildren(state *walkState, typeName ast.PdfName, parentType ast.PdfName) {
	// A kid with no standard type drops out of veraPDF's kidsStandardTypes, and a
	// Div, Part, or NonStruct kid contributes its own kids in its place, which
	// the walk judges against the same parent.
	if typeName == "" || iso32005PassThroughTypes[string(typeName)] {
		return
	}
	// Table children: Table may contain only TR, THead, TBody, TFoot, Caption.
	// THead/TBody/TFoot must contain only TR.
	// TR must contain only TH and TD.
	switch parentType {
	case "Table":
		switch typeName {
		case "TR", "THead", "TBody", "TFoot", "Caption":
			// Valid Table children.
		default:
			*state.results = append(*state.results,
				failf(Rule_14289_1_7_2_t03, "Table contains %s instead of TR/THead/TBody/TFoot/Caption", typeName)...)
		}
	case "THead", "TBody", "TFoot":
		// §7.2 t36 (THead) / t37 (TBody) / t38 (TFoot): may contain only TR.
		if typeName != "TR" && typeName != "Caption" {
			*state.results = append(*state.results,
				failf(tableSectionChildRule(parentType), "%s contains %s instead of TR", parentType, typeName)...)
		}
	case "TR":
		switch typeName {
		case "TH", "TD":
			// Valid TR children.
		default:
			*state.results = append(*state.results,
				failf(Rule_14289_1_7_2_t10, "TR contains %s instead of TH/TD", typeName)...)
		}
	}
}

// validateTableSectionCounts checks that a Table has at most 1 THead, 1 TFoot,
// and that TFoot/THead require TBody (§7.2 t11-t14).
func validateTableSectionCounts(ctx context.Context, state *walkState, tableElem ast.PdfDict) {
	// veraPDF counts the sections over kidsStandardTypes: through the /RoleMap,
	// and through Div, Part, and NonStruct kids, as [iso32005Kids] reads them.
	kidKeys, _ := iso32005Kids(ctx, state, tableElem)

	var theadCount, tfootCount, tbodyCount, captionCount int
	for _, childType := range kidKeys {
		switch childType {
		case "THead":
			theadCount++
		case "TFoot":
			tfootCount++
		case "TBody":
			tbodyCount++
		case "Caption":
			captionCount++
		}
	}

	if theadCount > 1 {
		*state.results = append(*state.results,
			failf(Rule_14289_1_7_2_t11, "Table has %d THead children (max 1)", theadCount)...)
	}
	if tfootCount > 1 {
		*state.results = append(*state.results,
			failf(Rule_14289_1_7_2_t12, "Table has %d TFoot children (max 1)", tfootCount)...)
	}
	if tfootCount > 0 && tbodyCount == 0 {
		*state.results = append(*state.results,
			failf(Rule_14289_1_7_2_t13, "Table has TFoot but no TBody")...)
	}
	if theadCount > 0 && tbodyCount == 0 {
		*state.results = append(*state.results,
			failf(Rule_14289_1_7_2_t14, "Table has THead but no TBody")...)
	}
	if captionCount > 1 {
		*state.results = append(*state.results,
			failf(Rule_14289_1_7_2_t39, "Table has %d Caption children (max 1)", captionCount)...)
	}
}

// maxTableGridSlots bounds the notional slot count (rows times columns) of the
// grid built for the cell-intersection scan. /ColSpan and /RowSpan are read
// from the file, so a crafted table can declare a grid of billions of slots.
// This is an anti-DoS guard, not spec-mandated: a real tagged table stays far
// below a million slots, since even a 2000-row, 500-column table is an
// outlier, so a table above the cap is left unscanned rather than expanded.
const maxTableGridSlots = 1 << 20

// tableGridSpan is one cell's grid extent, in the units the intersection scan
// places cells with.
type tableGridSpan struct {
	row     int
	col     int
	colSpan int
	rowSpan int
}

// tableGridRowCount returns the grid height, and reports false when the
// declared spans exceed [maxTableGridSlots]. Only the first TD/TH of each row
// contributes: a cell with /RowSpan n claims the next n-1 rows, which are then
// skipped. This mirrors the height veraPDF derives for ISO 14289-1 §7.2 t15,
// and the rule is a verdict on cell placement, so the grid it is evaluated
// against has to be the same one.
func tableGridRowCount(ctx context.Context, state *walkState, rows []ast.PdfDict) (int, bool) {
	count := 0
	for i := 0; i < len(rows); i++ {
		if ctx.Err() != nil {
			return 0, false
		}
		for _, cell := range resolveRowCells(ctx, state, rows[i]) {
			rowSpan := cellRowSpan(ctx, state, cell)
			if rowSpan > maxTableGridSlots || count > maxTableGridSlots-rowSpan {
				return 0, false
			}
			count += rowSpan
			if rowSpan > 1 {
				i += rowSpan - 1
			}
			break
		}
	}
	return count, true
}

// tableGridColumnCount returns the grid width, the sum of the /ColSpan values
// of the first row's cells, and reports false when that sum exceeds
// [maxTableGridSlots].
func tableGridColumnCount(ctx context.Context, state *walkState, row ast.PdfDict) (int, bool) {
	count := 0
	for _, cell := range resolveRowCells(ctx, state, row) {
		colSpan := cellColSpan(ctx, state, cell)
		if colSpan > maxTableGridSlots || count > maxTableGridSlots-colSpan {
			return 0, false
		}
		count += colSpan
	}
	return count, true
}

// tableCellIntersection places every TD/TH cell of the table on the grid and
// returns the first pair of cells that claim the same slot: the cell being
// placed, then the cell already holding the slot. found is false when the
// table has no such pair.
//
// Per ISO 14289-1 §7.2, a table cell shall not intersect another cell. A cell
// takes the first free slot of its row, then claims /RowSpan by /ColSpan slots
// from there, so a /RowSpan carried down from an earlier row shifts the
// following row's cells rather than colliding with them. An intersection needs
// a cell wide or tall enough to reach past a free slot into a claimed one.
//
// The scan stops without a verdict at the first cell whose span leaves the
// grid, and at the first row holding no cells: both are irregularities the
// table-level rules report (§7.2 t41 for a /RowSpan past the last row, t42/t43
// for a row whose columns do not add up), and a grid that is already
// inconsistent says nothing about intersection.
func tableCellIntersection(ctx context.Context, state *walkState, rows []ast.PdfDict) (placed, occupant tableGridSpan, found bool) {
	numRows, ok := tableGridRowCount(ctx, state, rows)
	if !ok || numRows == 0 {
		return placed, occupant, false
	}
	numCols, ok := tableGridColumnCount(ctx, state, rows[0])
	if !ok || numCols == 0 || numRows > maxTableGridSlots/numCols {
		return placed, occupant, false
	}

	grid := make(map[[2]int]tableGridSpan)
	for row := range rows {
		if ctx.Err() != nil {
			return placed, occupant, false
		}
		col, hasCell := 0, false
		for _, cell := range resolveRowCells(ctx, state, rows[row]) {
			hasCell = true
			colSpan := cellColSpan(ctx, state, cell)
			rowSpan := cellRowSpan(ctx, state, cell)
			for col < numCols {
				if _, taken := grid[[2]int{row, col}]; !taken {
					break
				}
				col++
			}
			// The first half of each guard keeps the sum from overflowing;
			// both spans are capped by the grid they are compared against.
			if colSpan > numCols || col+colSpan > numCols {
				return placed, occupant, false
			}
			if rowSpan > numRows || row+rowSpan > numRows {
				return placed, occupant, false
			}
			span := tableGridSpan{row: row, col: col, colSpan: colSpan, rowSpan: rowSpan}
			for r := range rowSpan {
				for c := range colSpan {
					slot := [2]int{row + r, col + c}
					if held, taken := grid[slot]; taken {
						return span, held, true
					}
					grid[slot] = span
				}
			}
			col += colSpan
		}
		if !hasCell {
			return placed, occupant, false
		}
	}
	return placed, occupant, false
}

// validateTableCellIntersection fires ISO 14289-1 §7.2 t15 on each of the two
// cells that first claim the same grid slot. The rule is scoped to the cell,
// not the table, so an intersection is two findings: the cell being placed and
// the cell it lands on.
func validateTableCellIntersection(ctx context.Context, state *walkState, tableElem ast.PdfDict) {
	rows := collectTableRows(ctx, state, tableElem)
	placed, occupant, found := tableCellIntersection(ctx, state, rows)
	if !found {
		return
	}
	rule := Rule_14289_1_7_2_t15
	if state.profile == "PDF/UA-2" {
		rule = Rule_14289_2_8_2_5_26_t01
	}
	*state.results = append(*state.results,
		failf(rule, "table cell at row %d column %d intersects the cell at row %d column %d",
			placed.row+1, placed.col+1, occupant.row+1, occupant.col+1)...)
	*state.results = append(*state.results,
		failf(rule, "table cell at row %d column %d is intersected by the cell at row %d column %d",
			occupant.row+1, occupant.col+1, placed.row+1, placed.col+1)...)
}

// tableGridCell records one logical cell's placement in the table grid,
// using the same ColSpan/RowSpan carry model as computeEffectiveColumns.
type tableGridCell struct {
	elem    ast.PdfDict
	isTH    bool
	row     int
	col     int
	colSpan int
	rowSpan int
}

// buildTableGrid places every TD/TH cell of the given rows on the grid.
func buildTableGrid(ctx context.Context, state *walkState, rows []ast.PdfDict) []tableGridCell {
	var cells []tableGridCell
	carry := make(map[int]int)
	for ri, row := range rows {
		colPos := 0
		for _, cell := range resolveRowCells(ctx, state, row) {
			for carry[colPos] > 0 {
				colPos++
			}
			cs := cellColSpan(ctx, state, cell)
			rs := cellRowSpan(ctx, state, cell)
			typeName, _ := document.ResolveName(ctx, state.doc, cell["S"])
			cells = append(cells, tableGridCell{
				elem: cell, isTH: iso32005Key(ctx, state, cell, typeName) == "TH",
				row: ri, col: colPos, colSpan: cs, rowSpan: rs,
			})
			if rs > 1 {
				for c := range cs {
					carry[colPos+c] = rs
				}
			}
			colPos += cs
		}
		for k, v := range carry {
			if v <= 1 {
				delete(carry, k)
			} else {
				carry[k] = v - 1
			}
		}
	}
	return cells
}

// cellAttrValue returns the named key from a cell's /A attribute dict or
// array of dicts, or nil when absent.
func cellAttrValue(ctx context.Context, doc *document.Document, cell ast.PdfDict, key ast.PdfName) ast.PdfObject {
	aObj := cell["A"]
	if aObj == nil {
		return nil
	}
	if d, err := document.ResolveDict(ctx, doc, aObj); err == nil && d != nil {
		return d[key]
	}
	arr, err := document.ResolveArray(ctx, doc, aObj)
	if err != nil {
		return nil
	}
	for _, item := range arr {
		d, derr := document.ResolveDict(ctx, doc, item)
		if derr != nil || d == nil {
			continue
		}
		if v, ok := d[key]; ok {
			return v
		}
	}
	return nil
}

// cellHeaders returns the decoded /Headers ID list from a cell's attributes.
func cellHeaders(ctx context.Context, doc *document.Document, cell ast.PdfDict) []string {
	hObj := cellAttrValue(ctx, doc, cell, "Headers")
	if hObj == nil {
		return nil
	}
	arr, err := document.ResolveArray(ctx, doc, hObj)
	if err != nil {
		if s, ok := hObj.(ast.PdfString); ok {
			return []string{string(s)}
		}
		return nil
	}
	var out []string
	for _, item := range arr {
		if s, ok := item.(ast.PdfString); ok {
			out = append(out, string(s))
		}
	}
	return out
}

// cellScope returns the /Scope attribute name ("Row", "Column", "Both") or "".
func cellScope(ctx context.Context, doc *document.Document, cell ast.PdfDict) string {
	sObj := cellAttrValue(ctx, doc, cell, "Scope")
	if sObj == nil {
		return ""
	}
	name, err := document.ResolveName(ctx, doc, sObj)
	if err != nil {
		return ""
	}
	return string(name)
}

// overlaps reports whether two [start, start+span) grid ranges intersect.
func overlaps(aStart, aSpan, bStart, bSpan int) bool {
	return aStart < bStart+bSpan && bStart < aStart+aSpan
}

// validateTableHeaderDetermination checks PDF/UA-2 §8.2.5.26 t5/t6 and PDF/UA-1
// §7.5 t1/t2 on the TDs of a table that contains TH cells, stopping at the first
// TD whose headers it cannot determine. Per ISO 32000-2 Table 384, a TD is
// connected to a header when its /Headers list names a TH /ID in the same
// table, or when a TH /Scope covers the TD's grid position (Row: shared row;
// Column: shared column; Both: either). /Headers entries naming no TH in
// the table are unknown headers (t6); a TD with neither mechanism is
// unconnected (t5). A TH without /Scope connects nothing, because /Scope and
// /Headers are the only two header-association mechanisms ISO 32000-2 Table
// 384 defines: a header row that omits /Scope establishes no association.
func validateTableHeaderDetermination(ctx context.Context, state *walkState, tableElem ast.PdfDict) {
	rows := collectTableRows(ctx, state, tableElem)
	if len(rows) == 0 {
		return
	}
	cells := buildTableGrid(ctx, state, rows)

	thIDs := make(map[string]bool)
	hasTH := false
	// tableHasExplicitScope reports whether any TH carries a /Scope. veraPDF
	// applies the ISO 32000-2 §14.8.5.7 implicit-scope model (a no-/Scope TH
	// headers the cells below/right of it) only to a table that uses no explicit
	// /Scope at all. Once any TH carries /Scope the table is in explicit mode, and
	// a TH that omits /Scope connects nothing: §8.2.5.26 t5/t6 then fire on a TD
	// whose only positional headers are those no-/Scope THs.
	tableHasExplicitScope := false
	tableHasUnscopedTH := false
	for _, c := range cells {
		if !c.isTH {
			continue
		}
		hasTH = true
		if id, ok := c.elem["ID"].(ast.PdfString); ok {
			thIDs[string(id)] = true
		}
		if cellScope(ctx, state.doc, c.elem) != "" {
			tableHasExplicitScope = true
		} else {
			tableHasUnscopedTH = true
		}
	}
	if !hasTH {
		return
	}

	// veraPDF settles header determination by /Scope first and only falls back
	// to /Headers and a positional search when at least one TH carries no
	// /Scope (GFSETable.checkTable calls hasScope, and reaches hasHeaders only
	// when it returns false). A table whose TH cells are all scoped therefore
	// reaches neither t5 nor t6. The clause says nothing about that order, so
	// it is taken from the implementation and confirmed by probe: the same
	// table fires t5 with an unscoped TH and is silent with a scoped one.
	if state.profile == "PDF/UA-2" && !tableHasUnscopedTH {
		return
	}

	for _, td := range cells {
		if td.isTH {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		// veraPDF exempts the cell in the top left corner from the fallback,
		// which is the one position no header can precede in either direction.
		if state.profile == "PDF/UA-2" && td.row == 0 && td.col == 0 {
			continue
		}

		headers := cellHeaders(ctx, state.doc, td.elem)
		var unknown []string
		connected := false
		for _, id := range headers {
			if thIDs[id] {
				connected = true
			} else {
				unknown = append(unknown, id)
			}
		}

		// Positional model per ISO 32000-2 Table 384: /Scope makes a TH
		// pertain to the REST of its column (cells below) or row (cells
		// after). A TD with no positionally pertinent TH at all (e.g. the
		// corner cell beside a header row) has nothing to determine and
		// passes vacuously, since §8.2.5.26 only requires a header where one
		// is positionally pertinent. A TD with pertinent THs whose /Scope
		// fails to cover it remains unconnected and fails.
		pertinent := false
		if !connected {
			for _, th := range cells {
				if !th.isTH {
					continue
				}
				aboveInColumn := overlaps(th.col, th.colSpan, td.col, td.colSpan) && th.row < td.row
				leftInRow := overlaps(th.row, th.rowSpan, td.row, td.rowSpan) && th.col < td.col
				if !aboveInColumn && !leftInRow {
					continue
				}
				pertinent = true
				switch cellScope(ctx, state.doc, th.elem) {
				case "Row":
					connected = leftInRow
				case "Column":
					connected = aboveInColumn
				case "Both":
					connected = true
				default:
					// No explicit /Scope. PDF/UA-1 §7.5 t1 literally requires TH
					// cells to carry a /Scope when the structure is not determinable
					// via Headers/IDs, so a no-/Scope TH connects nothing under UA-1.
					// PDF/UA-2 §8.2.5.26 instead applies the ISO 32000-2:2020,
					// 14.8.5.7 implicit-scope model: a TH with no /Scope headers the
					// cells below it in its column and to the right in its row. This
					// TH is positionally pertinent (above-in-column or left-in-row),
					// so it connects the TD. veraPDF applies this implicit model only
					// when the table uses no explicit /Scope anywhere; a table that
					// mixes scoped and unscoped THs is in explicit mode, where an
					// unscoped TH connects nothing.
					if state.profile == "PDF/UA-2" && !tableHasExplicitScope {
						connected = true
					}
				}
				if connected {
					break
				}
			}
			// A TD with no positionally pertinent TH is the case veraPDF
			// reports as "Headers for this table cell cannot be determined
			// algorithmically", so under PDF/UA-2 it stays unconnected.
			// PDF/UA-1 keeps the vacuous pass, which matches veraPDF there.
			if !pertinent && len(headers) == 0 && state.profile != "PDF/UA-2" {
				connected = true
			}
		}

		// PDF/UA-1 §7.5 splits the same TD model into complementary halves:
		// t1 fails an unconnected TD with NO unknown /Headers refs (a missing
		// association), t2 fails an unconnected TD whose /Headers name unknown
		// IDs (a dangling reference). PDF/UA-2 keys the same split as
		// §8.2.5.26 t5/t6.
		ua1 := state.profile == "PDF/UA-1"
		switch {
		case connected:
			continue
		case len(unknown) > 0:
			rule := Rule_14289_2_8_2_5_26_t06
			if ua1 {
				rule = Rule_14289_1_7_5_t02
			}
			*state.results = append(*state.results,
				failf(rule, "TD references unknown header ID(s) %v", unknown)...)
		default:
			rule := Rule_14289_2_8_2_5_26_t05
			if ua1 {
				rule = Rule_14289_1_7_5_t01
			}
			*state.results = append(*state.results,
				fail(rule, "TD has no determinable header cells in a table containing TH")...)
		}

		// veraPDF's fallback stops at the first cell whose headers it cannot
		// determine, so one table yields one verdict rather than one per cell,
		// under PDF/UA-1 as under PDF/UA-2: measured on tables of two, four, and
		// six unconnected cells, each reported once. Reporting every cell would
		// name the same defect repeatedly and, since the two tests split by
		// whether the cell named unknown IDs, could report both halves of the
		// split for a single table.
		return
	}
}

// reportRowSpanOverrun fires when a /RowSpan reaches past the last row the
// table declares, and reports whether it did.
//
// Such a span puts cells in rows no TR declares, so the row-by-row column
// comparison never sees them: every declared row still agrees. Which rule
// answers for it turns on where the overrunning cell sits, measured against
// veraPDF across two, three and four column tables: a span starting in the
// first column answers the column-gap rule (ISO 14289-1 7.2 t43, ISO 14289-2
// 8.2.5.26 t4), and a span starting anywhere else answers the row-span rule
// (7.2 t41, 8.2.5.26 t2). That split follows veraPDF's cell placement rather
// than anything the clauses say, so it is recorded as measured behaviour.
func reportRowSpanOverrun(ctx context.Context, state *walkState, rows []ast.PdfDict) bool {
	col, row, ok := firstRowSpanOverrun(ctx, state, rows)
	if !ok {
		return false
	}

	rule := Rule_14289_1_7_2_t41
	if state.profile == "PDF/UA-2" {
		rule = Rule_14289_2_8_2_5_26_t02
	}
	if col == 0 {
		rule = tableColumnRule(state.profile, false)
	}
	if rule.Specification == "" {
		return false
	}
	*state.results = append(*state.results,
		failf(rule, "Table row %d has a RowSpan reaching past the last row of the table",
			row+1)...)
	return true
}

// firstRowSpanOverrun returns the starting column and row of the first cell
// whose /RowSpan reaches past the last declared row.
//
// The placement mirrors [computeEffectiveColumns]: a cell takes the first
// column no carried span already holds, so the column reported is the one the
// cell actually occupies rather than its index among its row's cells.
func firstRowSpanOverrun(ctx context.Context, state *walkState, rows []ast.PdfDict) (col, row int, ok bool) {
	carry := make(map[int]int)
	for ri, rowDict := range rows {
		if ctx.Err() != nil {
			return 0, 0, false
		}
		colPos := 0
		for _, cell := range resolveRowCells(ctx, state, rowDict) {
			for carry[colPos] > 0 {
				colPos++
			}
			cs := cellColSpan(ctx, state, cell)
			rs := cellRowSpan(ctx, state, cell)
			if ri+rs > len(rows) {
				return colPos, ri, true
			}
			if rs > 1 {
				for c := range cs {
					carry[colPos+c] = rs
				}
			}
			colPos += cs
		}
		for k, v := range carry {
			if v <= 1 {
				delete(carry, k)
			} else {
				carry[k] = v - 1
			}
		}
	}
	return 0, 0, false
}
