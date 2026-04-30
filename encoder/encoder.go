package encoder

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/xuri/excelize/v2"
)

var emailRegex = regexp.MustCompile(`^[a-zA-Z0-9_.+\-]+@[a-zA-Z0-9\-]+\.[a-zA-Z0-9.\-]+$`)

type WorkbookEncoding struct {
	FileName           string              `json:"file_name"`
	Sheets             map[string]SheetOut `json:"sheets"`
	CompressionMetrics CompressionMetrics  `json:"compression_metrics"`
}

type SheetOut struct {
	StructuralAnchors StructuralAnchors   `json:"structural_anchors"`
	Cells             map[string][]string `json:"cells"`
	Formats           map[string][]string `json:"formats"`
	NumericRanges     map[string][]string `json:"numeric_ranges"`
}

type StructuralAnchors struct {
	Rows    []int    `json:"rows"`
	Columns []string `json:"columns"`
}

type CompressionMetrics struct {
	Sheets  map[string]SheetCompression `json:"sheets"`
	Overall SheetCompression            `json:"overall"`
}

type SheetCompression struct {
	OriginalTokens          int     `json:"original_tokens"`
	AfterAnchorTokens       int     `json:"after_anchor_tokens"`
	AfterInvertedIndexToken int     `json:"after_inverted_index_tokens"`
	AfterFormatTokens       int     `json:"after_format_tokens"`
	FinalTokens             int     `json:"final_tokens"`
	AnchorRatio             float64 `json:"anchor_ratio"`
	InvertedIndexRatio      float64 `json:"inverted_index_ratio"`
	FormatRatio             float64 `json:"format_ratio"`
	OverallRatio            float64 `json:"overall_ratio"`
}

type workbook struct {
	file       *excelize.File
	styleCache map[int]*excelize.Style
}

type sheetSnapshot struct {
	name         string
	maxRow       int
	maxCol       int
	cells        map[string]cellInfo
	mergedByCell map[string]mergedRegion
}

type cellInfo struct {
	Ref          string
	Value        string
	NumberFormat string
	StyleKey     string
	Bold         bool
	Centered     bool
	SemanticType string
	IsMerged     bool
	MergeRange   string
}

type mergedRegion struct {
	Start string
	End   string
	Value string
	Ref   string
}

type semanticBucket struct {
	NFS  string `json:"nfs"`
	Type string `json:"type"`
}

type ProgressUpdate struct {
	Percent         int    `json:"percent"`
	Stage           string `json:"stage"`
	Sheet           string `json:"sheet,omitempty"`
	CompletedSheets int    `json:"completed_sheets,omitempty"`
	TotalSheets     int    `json:"total_sheets,omitempty"`
}

func CalculateCompressionRatio(originalTokens, compressedTokens int) float64 {
	if compressedTokens == 0 {
		return 0.0
	}
	if originalTokens == 0 {
		return 1.0
	}
	return float64(originalTokens) / float64(compressedTokens)
}

func SpreadsheetLLMEncode(excelPath, outputPath string, k int, vanilla bool) (*WorkbookEncoding, error) {
	return SpreadsheetLLMEncodeWithProgress(excelPath, outputPath, k, vanilla, nil)
}

func SpreadsheetLLMEncodeWithProgress(excelPath, outputPath string, k int, vanilla bool, progress func(ProgressUpdate)) (*WorkbookEncoding, error) {
	if vanilla {
		_, err := VanillaEncode(excelPath, outputPath)
		return nil, err
	}

	reportProgress(progress, ProgressUpdate{Percent: 5, Stage: "Opening workbook"})
	wb, err := openWorkbook(excelPath)
	if err != nil {
		return nil, err
	}
	defer wb.file.Close()

	sheetsEncoding := make(map[string]SheetOut)
	metrics := CompressionMetrics{Sheets: make(map[string]SheetCompression)}

	var overallOrig, overallAnchor, overallIndex, overallFormat, overallFinal int
	sheetNames := wb.file.GetSheetList()
	totalSheets := len(sheetNames)

	for idx, sheetName := range sheetNames {
		reportProgress(progress, ProgressUpdate{
			Percent:         sheetPercent(idx, totalSheets, 12),
			Stage:           "Scanning sheet",
			Sheet:           sheetName,
			CompletedSheets: idx,
			TotalSheets:     totalSheets,
		})
		sheet, err := wb.openSheet(sheetName)
		if err != nil {
			return nil, err
		}
		if sheet.maxRow <= 1 && sheet.maxCol <= 1 {
			continue
		}

		originalCells := make(map[string]string)
		for row := 1; row <= sheet.maxRow; row++ {
			for col := 1; col <= sheet.maxCol; col++ {
				ref := mustCellName(col, row)
				info := sheet.cells[ref]
				if info.Value != "" {
					originalCells[ref] = info.Value
				}
			}
		}
		originalTokens := jsonSize(originalCells)

		rowAnchors, colAnchors := findStructuralAnchors(sheet, k)
		reportProgress(progress, ProgressUpdate{
			Percent:         sheetPercent(idx, totalSheets, 28),
			Stage:           "Finding structural anchors",
			Sheet:           sheetName,
			CompletedSheets: idx,
			TotalSheets:     totalSheets,
		})
		keptRows, keptCols := extractCellsNearAnchors(sheet, rowAnchors, colAnchors, 0)
		keptRows, keptCols = compressHomogeneousRegions(sheet, keptRows, keptCols)

		anchorCells := make(map[string]string)
		for _, row := range keptRows {
			for _, col := range keptCols {
				ref := mustCellName(col, row)
				info := sheet.cells[ref]
				if info.Value != "" {
					anchorCells[ref] = info.Value
				}
			}
		}
		anchorTokens := jsonSize(anchorCells)

		invertedIndex, semanticMap := createInvertedIndex(sheet, keptRows, keptCols)
		mergedIndex := createInvertedIndexTranslation(invertedIndex)
		reportProgress(progress, ProgressUpdate{
			Percent:         sheetPercent(idx, totalSheets, 48),
			Stage:           "Building inverted index",
			Sheet:           sheetName,
			CompletedSheets: idx,
			TotalSheets:     totalSheets,
		})
		indexTokens := jsonSize(mergedIndex)

		aggregatedFormats := aggregateRegionsDFS(semanticMap)
		reportProgress(progress, ProgressUpdate{
			Percent:         sheetPercent(idx, totalSheets, 66),
			Stage:           "Aggregating formats",
			Sheet:           sheetName,
			CompletedSheets: idx,
			TotalSheets:     totalSheets,
		})
		formatTokens := jsonSize(aggregatedFormats)

		numericMap := make(map[string][]string)
		for key, refs := range semanticMap {
			decoded := semanticBucket{}
			if err := json.Unmarshal([]byte(key), &decoded); err == nil {
				switch decoded.Type {
				case "numeric", "integer", "float":
					numericMap[key] = append([]string(nil), refs...)
				}
			}
		}
		numericRanges := aggregateRegionsDFS(numericMap)

		sheetEncoding := SheetOut{
			StructuralAnchors: StructuralAnchors{
				Rows:    rowAnchors,
				Columns: toColumnLetters(colAnchors),
			},
			Cells:         mergedIndex,
			Formats:       aggregatedFormats,
			NumericRanges: numericRanges,
		}
		finalTokens := jsonSize(sheetEncoding)

		compression := SheetCompression{
			OriginalTokens:          originalTokens,
			AfterAnchorTokens:       anchorTokens,
			AfterInvertedIndexToken: indexTokens,
			AfterFormatTokens:       formatTokens,
			FinalTokens:             finalTokens,
			AnchorRatio:             CalculateCompressionRatio(originalTokens, anchorTokens),
			InvertedIndexRatio:      CalculateCompressionRatio(originalTokens, indexTokens),
			FormatRatio:             CalculateCompressionRatio(originalTokens, formatTokens),
			OverallRatio:            CalculateCompressionRatio(originalTokens, finalTokens),
		}

		sheetsEncoding[sheetName] = sheetEncoding
		metrics.Sheets[sheetName] = compression
		overallOrig += originalTokens
		overallAnchor += anchorTokens
		overallIndex += indexTokens
		overallFormat += formatTokens
		overallFinal += finalTokens
		reportProgress(progress, ProgressUpdate{
			Percent:         sheetPercent(idx+1, totalSheets, 84),
			Stage:           "Finished sheet",
			Sheet:           sheetName,
			CompletedSheets: idx + 1,
			TotalSheets:     totalSheets,
		})
	}

	metrics.Overall = SheetCompression{
		OriginalTokens:          overallOrig,
		AfterAnchorTokens:       overallAnchor,
		AfterInvertedIndexToken: overallIndex,
		AfterFormatTokens:       overallFormat,
		FinalTokens:             overallFinal,
		AnchorRatio:             CalculateCompressionRatio(overallOrig, overallAnchor),
		InvertedIndexRatio:      CalculateCompressionRatio(overallOrig, overallIndex),
		FormatRatio:             CalculateCompressionRatio(overallOrig, overallFormat),
		OverallRatio:            CalculateCompressionRatio(overallOrig, overallFinal),
	}

	fullEncoding := &WorkbookEncoding{
		FileName:           filepath.Base(excelPath),
		Sheets:             sheetsEncoding,
		CompressionMetrics: metrics,
	}

	reportProgress(progress, ProgressUpdate{Percent: 96, Stage: "Writing output"})
	if outputPath != "" {
		payload, err := json.MarshalIndent(fullEncoding, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(outputPath, payload, 0o644); err != nil {
			return nil, err
		}
	}

	reportProgress(progress, ProgressUpdate{Percent: 100, Stage: "Complete", CompletedSheets: totalSheets, TotalSheets: totalSheets})
	return fullEncoding, nil
}

func VanillaEncode(excelPath, outputPath string) (map[string]string, error) {
	wb, err := openWorkbook(excelPath)
	if err != nil {
		return nil, err
	}
	defer wb.file.Close()

	content := make(map[string]string)
	for _, sheetName := range wb.file.GetSheetList() {
		sheet, err := wb.openSheet(sheetName)
		if err != nil {
			return nil, err
		}

		lines := make([]string, 0, sheet.maxRow)
		for row := 1; row <= sheet.maxRow; row++ {
			parts := make([]string, 0, sheet.maxCol)
			for col := 1; col <= sheet.maxCol; col++ {
				ref := mustCellName(col, row)
				value := sheet.cells[ref].Value
				parts = append(parts, fmt.Sprintf("%s,%s", ref, value))
			}
			lines = append(lines, strings.Join(parts, "|"))
		}
		content[sheetName] = strings.Join(lines, "\n")
	}

	if outputPath != "" {
		for _, sheetName := range wb.file.GetSheetList() {
			if err := os.WriteFile(outputPath, []byte(content[sheetName]), 0o644); err != nil {
				return nil, err
			}
			break
		}
	}

	return content, nil
}

func openWorkbook(path string) (*workbook, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("file not found: %s", path)
		}
		return nil, err
	}
	file, err := excelize.OpenFile(path)
	if err != nil {
		return nil, err
	}
	return &workbook{file: file, styleCache: make(map[int]*excelize.Style)}, nil
}

func (wb *workbook) openSheet(sheetName string) (*sheetSnapshot, error) {
	maxRow, maxCol, err := getSheetBounds(wb.file, sheetName)
	if err != nil {
		return nil, err
	}

	mergedByCell := make(map[string]mergedRegion)
	mergedCells, err := wb.file.GetMergeCells(sheetName)
	if err != nil {
		return nil, err
	}
	for _, merged := range mergedCells {
		start := merged.GetStartAxis()
		end := merged.GetEndAxis()
		value, _ := wb.file.GetCellValue(sheetName, start)
		region := mergedRegion{
			Start: start,
			End:   end,
			Value: value,
			Ref:   fmt.Sprintf("%s:%s", start, end),
		}
		startCol, startRow, err := excelize.CellNameToCoordinates(start)
		if err != nil {
			continue
		}
		endCol, endRow, err := excelize.CellNameToCoordinates(end)
		if err != nil {
			continue
		}
		for row := startRow; row <= endRow; row++ {
			for col := startCol; col <= endCol; col++ {
				mergedByCell[mustCellName(col, row)] = region
			}
		}
	}

	cells := make(map[string]cellInfo, maxRow*maxCol)
	for row := 1; row <= maxRow; row++ {
		for col := 1; col <= maxCol; col++ {
			ref := mustCellName(col, row)
			value, _ := wb.file.GetCellValue(sheetName, ref)
			styleID, _ := wb.file.GetCellStyle(sheetName, ref)
			style := wb.getStyle(styleID)
			numberFormat := getNumberFormatString(style)
			semanticType := detectSemanticType(value, numberFormat)
			info := cellInfo{
				Ref:          ref,
				Value:        value,
				NumberFormat: numberFormat,
				StyleKey:     getCellStyleKey(style),
				Bold:         styleFontBold(style),
				Centered:     styleAlignmentCentered(style),
				SemanticType: semanticType,
			}
			if region, ok := mergedByCell[ref]; ok {
				info.IsMerged = true
				info.MergeRange = region.Ref
				if region.Value != "" {
					info.Value = region.Value
					info.SemanticType = detectSemanticType(region.Value, numberFormat)
				}
			}
			cells[ref] = info
		}
	}

	return &sheetSnapshot{
		name:         sheetName,
		maxRow:       maxRow,
		maxCol:       maxCol,
		cells:        cells,
		mergedByCell: mergedByCell,
	}, nil
}

func (wb *workbook) getStyle(styleID int) *excelize.Style {
	if style, ok := wb.styleCache[styleID]; ok {
		return style
	}
	style, err := wb.file.GetStyle(styleID)
	if err != nil || style == nil {
		style = &excelize.Style{}
	}
	wb.styleCache[styleID] = style
	return style
}

func getSheetBounds(file *excelize.File, sheetName string) (int, int, error) {
	maxRow := 0
	maxCol := 0

	dimension, err := file.GetSheetDimension(sheetName)
	if err == nil && dimension != "" {
		parts := strings.Split(dimension, ":")
		end := parts[len(parts)-1]
		col, row, err := excelize.CellNameToCoordinates(end)
		if err == nil {
			maxRow = row
			maxCol = col
		}
	}

	rows, err := file.GetRows(sheetName)
	if err != nil {
		return 0, 0, err
	}
	if len(rows) > maxRow {
		maxRow = len(rows)
	}
	for _, row := range rows {
		if len(row) > maxCol {
			maxCol = len(row)
		}
	}
	if maxRow == 0 {
		maxRow = 1
	}
	if maxCol == 0 {
		maxCol = 1
	}
	return maxRow, maxCol, nil
}

func findBoundaryCandidates(sheet *sheetSnapshot) ([]int, []int) {
	rowProfiles := make([][]string, 0, sheet.maxRow)
	for row := 1; row <= sheet.maxRow; row++ {
		profile := make([]string, 0, sheet.maxCol)
		for col := 1; col <= sheet.maxCol; col++ {
			ref := mustCellName(col, row)
			info := sheet.cells[ref]
			profile = append(profile, fmt.Sprintf("%s|%t|%s", info.Value, info.IsMerged, info.StyleKey))
		}
		rowProfiles = append(rowProfiles, profile)
	}

	colProfiles := make([][]string, 0, sheet.maxCol)
	for col := 1; col <= sheet.maxCol; col++ {
		profile := make([]string, 0, sheet.maxRow)
		for row := 1; row <= sheet.maxRow; row++ {
			ref := mustCellName(col, row)
			info := sheet.cells[ref]
			profile = append(profile, fmt.Sprintf("%s|%t|%s", info.Value, info.IsMerged, info.StyleKey))
		}
		colProfiles = append(colProfiles, profile)
	}

	rowCandidates := map[int]struct{}{}
	for idx := 1; idx < len(rowProfiles); idx++ {
		if !stringSlicesEqual(rowProfiles[idx], rowProfiles[idx-1]) {
			rowCandidates[idx] = struct{}{}
			rowCandidates[idx+1] = struct{}{}
		}
	}

	colCandidates := map[int]struct{}{}
	for idx := 1; idx < len(colProfiles); idx++ {
		if !stringSlicesEqual(colProfiles[idx], colProfiles[idx-1]) {
			colCandidates[idx] = struct{}{}
			colCandidates[idx+1] = struct{}{}
		}
	}

	rows := sortedKeys(rowCandidates)
	cols := sortedKeys(colCandidates)
	candidates := make([][4]int, 0)
	if len(rows) > 0 && len(cols) > 0 {
		for i := 0; i < len(rows); i++ {
			for j := i + 1; j < len(rows); j++ {
				for k := 0; k < len(cols); k++ {
					for l := k + 1; l < len(cols); l++ {
						candidates = append(candidates, [4]int{rows[i], cols[k], rows[j], cols[l]})
					}
				}
			}
		}
	}

	candidates = filterUnreasonableCandidates(sheet, candidates)
	candidates = filterOverlappingCandidates(sheet, candidates)

	finalRows := map[int]struct{}{}
	finalCols := map[int]struct{}{}
	for _, candidate := range candidates {
		finalRows[candidate[0]] = struct{}{}
		finalRows[candidate[2]] = struct{}{}
		finalCols[candidate[1]] = struct{}{}
		finalCols[candidate[3]] = struct{}{}
	}

	return sortedKeys(finalRows), sortedKeys(finalCols)
}

func filterUnreasonableCandidates(sheet *sheetSnapshot, candidates [][4]int) [][4]int {
	filtered := make([][4]int, 0, len(candidates))
	for _, candidate := range candidates {
		r1, c1, r2, c2 := candidate[0], candidate[1], candidate[2], candidate[3]
		if r2-r1 < 1 || c2-c1 < 1 {
			continue
		}

		numCells := (r2 - r1 + 1) * (c2 - c1 + 1)
		populated := 0
		for row := r1; row <= r2; row++ {
			for col := c1; col <= c2; col++ {
				if sheet.cells[mustCellName(col, row)].Value != "" {
					populated++
				}
			}
		}
		if numCells == 0 || float64(populated)/float64(numCells) < 0.1 {
			continue
		}

		hasHeader := false
		for row := r1; row <= r2; row++ {
			if isHeaderRow(sheet, row) {
				hasHeader = true
				break
			}
		}
		if !hasHeader {
			continue
		}

		filtered = append(filtered, candidate)
	}
	return filtered
}

func filterOverlappingCandidates(sheet *sheetSnapshot, candidates [][4]int) [][4]int {
	if len(candidates) == 0 {
		return nil
	}
	type scored struct {
		idx   int
		score int
	}
	scoredCandidates := make([]scored, 0, len(candidates))
	for idx, candidate := range candidates {
		r1, c1, r2, c2 := candidate[0], candidate[1], candidate[2], candidate[3]
		score := 0
		for row := r1; row <= min(r1+2, r2); row++ {
			if isHeaderRow(sheet, row) {
				score += 10
			}
		}
		score += (r2 - r1 + 1) * (c2 - c1 + 1)
		scoredCandidates = append(scoredCandidates, scored{idx: idx, score: score})
	}
	sort.Slice(scoredCandidates, func(i, j int) bool {
		return scoredCandidates[i].score > scoredCandidates[j].score
	})

	remaining := make([]int, 0, len(scoredCandidates))
	for _, item := range scoredCandidates {
		remaining = append(remaining, item.idx)
	}

	kept := make([]int, 0, len(remaining))
	for len(remaining) > 0 {
		current := remaining[0]
		remaining = remaining[1:]
		kept = append(kept, current)
		next := make([]int, 0, len(remaining))
		for _, idx := range remaining {
			if calculateIOU(candidates[current], candidates[idx]) < 0.5 {
				next = append(next, idx)
			}
		}
		remaining = next
	}

	filtered := make([][4]int, 0, len(kept))
	for _, idx := range kept {
		filtered = append(filtered, candidates[idx])
	}
	return filtered
}

func calculateIOU(a, b [4]int) float64 {
	interR1 := max(a[0], b[0])
	interC1 := max(a[1], b[1])
	interR2 := min(a[2], b[2])
	interC2 := min(a[3], b[3])

	interArea := max(0, interR2-interR1+1) * max(0, interC2-interC1+1)
	areaA := (a[2] - a[0] + 1) * (a[3] - a[1] + 1)
	areaB := (b[2] - b[0] + 1) * (b[3] - b[1] + 1)
	union := areaA + areaB - interArea
	if union <= 0 {
		return 0
	}
	return float64(interArea) / float64(union)
}

func findStructuralAnchors(sheet *sheetSnapshot, k int) ([]int, []int) {
	rowCandidates, colCandidates := findBoundaryCandidates(sheet)
	return extractKNeighborhood(rowCandidates, k, sheet.maxRow), extractKNeighborhood(colCandidates, k, sheet.maxCol)
}

func extractKNeighborhood(indices []int, k, maxIndex int) []int {
	expanded := map[int]struct{}{}
	for _, idx := range indices {
		for n := max(1, idx-k); n <= min(maxIndex, idx+k); n++ {
			expanded[n] = struct{}{}
		}
	}
	return sortedKeys(expanded)
}

func extractCellsNearAnchors(sheet *sheetSnapshot, rowAnchors, colAnchors []int, k int) ([]int, []int) {
	rowsToKeep := map[int]struct{}{}
	colsToKeep := map[int]struct{}{}
	for _, row := range rowAnchors {
		for n := max(1, row-k); n <= min(sheet.maxRow, row+k); n++ {
			rowsToKeep[n] = struct{}{}
		}
	}
	for _, col := range colAnchors {
		for n := max(1, col-k); n <= min(sheet.maxCol, col+k); n++ {
			colsToKeep[n] = struct{}{}
		}
	}
	return sortedKeys(rowsToKeep), sortedKeys(colsToKeep)
}

func compressHomogeneousRegions(sheet *sheetSnapshot, rows, cols []int) ([]int, []int) {
	rowHomogeneous := func(row int) bool {
		values := map[string]struct{}{}
		formats := map[string]struct{}{}
		for _, col := range cols {
			info := sheet.cells[mustCellName(col, row)]
			values[info.Value] = struct{}{}
			formats[info.NumberFormat] = struct{}{}
		}
		return len(values) <= 1 && len(formats) <= 1
	}
	colHomogeneous := func(col int) bool {
		values := map[string]struct{}{}
		formats := map[string]struct{}{}
		for _, row := range rows {
			info := sheet.cells[mustCellName(col, row)]
			values[info.Value] = struct{}{}
			formats[info.NumberFormat] = struct{}{}
		}
		return len(values) <= 1 && len(formats) <= 1
	}

	filteredRows := make([]int, 0, len(rows))
	for _, row := range rows {
		if !rowHomogeneous(row) {
			filteredRows = append(filteredRows, row)
		}
	}
	filteredCols := make([]int, 0, len(cols))
	for _, col := range cols {
		if !colHomogeneous(col) {
			filteredCols = append(filteredCols, col)
		}
	}
	return filteredRows, filteredCols
}

func createInvertedIndex(sheet *sheetSnapshot, keptRows, keptCols []int) (map[string][]string, map[string][]string) {
	invertedIndex := make(map[string][]string)
	semanticMap := make(map[string][]string)

	for _, row := range keptRows {
		for _, col := range keptCols {
			ref := mustCellName(col, row)
			info := sheet.cells[ref]
			value := info.Value
			if value != "" {
				invertedIndex[value] = append(invertedIndex[value], ref)
			}
			key := semanticKey(info.SemanticType, info.NumberFormat)
			semanticMap[key] = append(semanticMap[key], ref)
		}
	}

	return invertedIndex, semanticMap
}

func createInvertedIndexTranslation(invertedIndex map[string][]string) map[string][]string {
	mergedIndex := make(map[string][]string, len(invertedIndex))
	for value, refs := range invertedIndex {
		if strings.TrimSpace(value) == "" {
			continue
		}
		mergedIndex[value] = mergeRefs(refs)
	}
	return mergedIndex
}

func mergeRefs(refs []string) []string {
	coords := make([][2]int, 0, len(refs))
	seen := map[[2]int]struct{}{}
	for _, ref := range refs {
		col, row, err := excelize.CellNameToCoordinates(ref)
		if err != nil {
			continue
		}
		coord := [2]int{row, col}
		if _, ok := seen[coord]; ok {
			continue
		}
		seen[coord] = struct{}{}
		coords = append(coords, coord)
	}
	sort.Slice(coords, func(i, j int) bool {
		if coords[i][0] == coords[j][0] {
			return coords[i][1] < coords[j][1]
		}
		return coords[i][0] < coords[j][0]
	})

	cellSet := make(map[[2]int]struct{}, len(coords))
	for _, coord := range coords {
		cellSet[coord] = struct{}{}
	}
	processed := map[[2]int]struct{}{}
	ranges := make([]string, 0)

	for _, coord := range coords {
		row, col := coord[0], coord[1]
		if _, ok := processed[coord]; ok {
			continue
		}

		width := 1
		for {
			next := [2]int{row, col + width}
			if _, ok := cellSet[next]; !ok {
				break
			}
			if _, ok := processed[next]; ok {
				break
			}
			width++
		}

		height := 1
		for {
			nextRow := row + height
			valid := true
			for offset := 0; offset < width; offset++ {
				next := [2]int{nextRow, col + offset}
				if _, ok := cellSet[next]; !ok {
					valid = false
					break
				}
				if _, ok := processed[next]; ok {
					valid = false
					break
				}
			}
			if !valid {
				break
			}
			height++
		}

		startRef := mustCellName(col, row)
		endRef := mustCellName(col+width-1, row+height-1)
		if startRef == endRef {
			ranges = append(ranges, startRef)
		} else {
			ranges = append(ranges, fmt.Sprintf("%s:%s", startRef, endRef))
		}

		for r := row; r < row+height; r++ {
			for c := col; c < col+width; c++ {
				processed[[2]int{r, c}] = struct{}{}
			}
		}
	}

	return ranges
}

func aggregateRegionsDFS(formatMap map[string][]string) map[string][]string {
	aggregated := make(map[string][]string, len(formatMap))
	for key, refs := range formatMap {
		coords := make(map[[2]int]struct{}, len(refs))
		for _, ref := range refs {
			col, row, err := excelize.CellNameToCoordinates(ref)
			if err != nil {
				continue
			}
			coords[[2]int{row, col}] = struct{}{}
		}
		if len(coords) == 0 {
			aggregated[key] = []string{}
			continue
		}

		ordered := make([][2]int, 0, len(coords))
		for coord := range coords {
			ordered = append(ordered, coord)
		}
		sort.Slice(ordered, func(i, j int) bool {
			if ordered[i][0] == ordered[j][0] {
				return ordered[i][1] < ordered[j][1]
			}
			return ordered[i][0] < ordered[j][0]
		})

		visited := map[[2]int]struct{}{}
		regions := make([]string, 0)
		for _, start := range ordered {
			if _, ok := visited[start]; ok {
				continue
			}
			stack := [][2]int{start}
			component := make([][2]int, 0)

			for len(stack) > 0 {
				current := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if _, ok := visited[current]; ok {
					continue
				}
				if _, ok := coords[current]; !ok {
					continue
				}
				visited[current] = struct{}{}
				component = append(component, current)
				neighbors := [][2]int{
					{current[0] - 1, current[1]},
					{current[0] + 1, current[1]},
					{current[0], current[1] - 1},
					{current[0], current[1] + 1},
				}
				stack = append(stack, neighbors...)
			}

			rows := make(map[int][]int)
			for _, coord := range component {
				rows[coord[0]] = append(rows[coord[0]], coord[1])
			}

			rowKeys := make([]int, 0, len(rows))
			for row := range rows {
				rowKeys = append(rowKeys, row)
			}
			sort.Ints(rowKeys)

			pending := make([][4]int, 0)
			for _, row := range rowKeys {
				cols := rows[row]
				sort.Ints(cols)
				startCol := cols[0]
				prevCol := cols[0]
				for _, col := range cols[1:] {
					if col == prevCol+1 {
						prevCol = col
						continue
					}
					pending = append(pending, [4]int{row, row, startCol, prevCol})
					startCol = col
					prevCol = col
				}
				pending = append(pending, [4]int{row, row, startCol, prevCol})
			}

			merged := make([][4]int, 0)
			for _, run := range pending {
				extended := false
				for idx := range merged {
					if merged[idx][2] == run[2] && merged[idx][3] == run[3] && merged[idx][1] == run[0]-1 {
						merged[idx][1] = run[1]
						extended = true
						break
					}
				}
				if !extended {
					merged = append(merged, run)
				}
			}

			for _, region := range merged {
				startRef := mustCellName(region[2], region[0])
				endRef := mustCellName(region[3], region[1])
				if startRef == endRef {
					regions = append(regions, startRef)
				} else {
					regions = append(regions, fmt.Sprintf("%s:%s", startRef, endRef))
				}
			}
		}
		aggregated[key] = regions
	}
	return aggregated
}

func isHeaderRow(sheet *sheetSnapshot, row int) bool {
	numPopulated := 0
	numBold := 0
	numAllCaps := 0
	numStrings := 0
	numCentered := 0

	for col := 1; col <= sheet.maxCol; col++ {
		info := sheet.cells[mustCellName(col, row)]
		if strings.TrimSpace(info.Value) == "" {
			continue
		}
		numPopulated++
		if info.Bold {
			numBold++
		}
		if info.Centered {
			numCentered++
		}
		if isNumericString(info.Value) {
			continue
		}
		numStrings++
		if strings.ToUpper(info.Value) == info.Value && len(info.Value) > 1 {
			numAllCaps++
		}
	}

	if numPopulated == 0 {
		return false
	}
	if float64(numBold)/float64(numPopulated) > 0.6 {
		return true
	}
	if float64(numCentered)/float64(numPopulated) > 0.6 {
		return true
	}
	if numStrings > 0 && float64(numAllCaps)/float64(numStrings) > 0.6 {
		return true
	}
	return false
}

func inferCellDataType(value string) string {
	if strings.TrimSpace(value) == "" {
		return "empty"
	}
	if emailRegex.MatchString(value) {
		return "email"
	}
	upper := strings.ToUpper(strings.TrimSpace(value))
	if upper == "TRUE" || upper == "FALSE" {
		return "boolean"
	}
	if isNumericString(value) {
		return "numeric"
	}
	return "text"
}

func categorizeNumberFormat(numberFormat, value string) string {
	cellType := inferCellDataType(value)
	nf := strings.TrimSpace(numberFormat)
	if cellType != "numeric" && cellType != "datetime" {
		return "not_applicable"
	}
	if nf == "" || strings.EqualFold(nf, "General") {
		if cellType == "datetime" {
			return "datetime_general"
		}
		return "general"
	}
	if nf == "@" || strings.EqualFold(nf, "text") {
		return "text_format"
	}
	if strings.ContainsAny(nf, "$€£¥") {
		return "currency"
	}
	if strings.Contains(nf, "%") {
		return "percentage"
	}
	nfUpper := strings.ToUpper(nf)
	if strings.Contains(nfUpper, "E+") || strings.Contains(nfUpper, "E-") {
		return "scientific"
	}
	if strings.Contains(nf, "#") && strings.Contains(nf, "/") && strings.Contains(nf, "?") {
		return "fraction"
	}

	nfLower := strings.ToLower(nf)
	isDateFormat := false
	isTimeFormat := false
	dateKeywords := []string{"yyyy", "yy", "mmmm", "mmm", "mm", "dddd", "ddd", "dd", "d"}
	for _, keyword := range dateKeywords {
		if strings.Contains(nfLower, keyword) {
			isDateFormat = true
			break
		}
	}
	timeKeywords := []string{"hh", "h", "ss", "s", "am/pm", "a/p"}
	for _, keyword := range timeKeywords {
		if strings.Contains(nfLower, keyword) {
			isTimeFormat = true
			break
		}
	}
	if strings.Contains(nf, ":") {
		trimmed := strings.NewReplacer("0", "", "#", "", ",", "", ".", "").Replace(nf)
		if strings.Contains(trimmed, ":") {
			isTimeFormat = true
		}
	}
	if isDateFormat && isTimeFormat {
		return "datetime_custom"
	}
	if isDateFormat {
		return "date_custom"
	}
	if isTimeFormat {
		return "time_custom"
	}

	if cellType == "numeric" {
		switch nf {
		case "0", "#,##0":
			return "integer"
		case "0.00", "#,##0.00", "0.0", "#,##0.0":
			return "float"
		default:
			return "other_numeric"
		}
	}
	return "unknown_format_category"
}

func detectSemanticType(value, numberFormat string) string {
	dataType := inferCellDataType(value)
	if dataType == "email" {
		return "email"
	}
	category := categorizeNumberFormat(numberFormat, value)
	nfLower := strings.ToLower(numberFormat)

	switch category {
	case "percentage":
		return "percentage"
	case "currency":
		return "currency"
	case "date_custom", "datetime_custom", "datetime_general", "other_date":
		if (strings.Contains(nfLower, "yyyy") || strings.Contains(nfLower, "yy")) &&
			!strings.Contains(nfLower, "m") && !strings.Contains(nfLower, "d") {
			return "year"
		}
		return "date"
	case "time_custom":
		return "time"
	case "scientific":
		return "scientific_notation"
	}

	if dataType == "numeric" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			if mathMod(f, 1.0) == 0 || category == "integer" {
				return "integer"
			}
			if category == "float" || strings.Contains(value, ".") {
				return "float"
			}
		}
		return "numeric"
	}
	return dataType
}

func getNumberFormatString(style *excelize.Style) string {
	if style == nil {
		return "General"
	}
	if style.CustomNumFmt != nil && *style.CustomNumFmt != "" {
		return *style.CustomNumFmt
	}
	switch style.NumFmt {
	case 1:
		return "0"
	case 2:
		return "0.00"
	case 3:
		return "#,##0"
	case 4:
		return "#,##0.00"
	case 9:
		return "0%"
	case 10:
		return "0.00%"
	case 14:
		return "mm-dd-yy"
	case 20:
		return "h:mm"
	case 21:
		return "h:mm:ss"
	case 22:
		return "m/d/yy h:mm"
	case 49:
		return "@"
	case 0:
		return "General"
	default:
		return "General"
	}
}

func getCellStyleKey(style *excelize.Style) string {
	if style == nil {
		return "no_cell"
	}
	font := map[string]any{
		"bold":      styleFontBold(style),
		"italic":    styleFontItalic(style),
		"underline": styleFontUnderline(style),
		"size":      styleFontSize(style),
		"color":     styleFontColor(style),
	}
	border := map[string]any{
		"left":   borderStyle(style, "left"),
		"right":  borderStyle(style, "right"),
		"top":    borderStyle(style, "top"),
		"bottom": borderStyle(style, "bottom"),
	}
	fill := map[string]any{
		"type":  styleFillType(style),
		"color": styleFillColor(style),
	}
	alignment := map[string]any{
		"horizontal": styleAlignmentHorizontal(style),
		"vertical":   styleAlignmentVertical(style),
	}
	key := map[string]any{
		"font":      font,
		"border":    border,
		"fill":      fill,
		"alignment": alignment,
	}
	payload, _ := json.Marshal(key)
	return string(payload)
}

func styleFontBold(style *excelize.Style) bool {
	return style != nil && style.Font != nil && style.Font.Bold
}

func styleFontItalic(style *excelize.Style) bool {
	return style != nil && style.Font != nil && style.Font.Italic
}

func styleFontUnderline(style *excelize.Style) string {
	if style == nil || style.Font == nil {
		return ""
	}
	return style.Font.Underline
}

func styleFontSize(style *excelize.Style) float64 {
	if style == nil || style.Font == nil {
		return 0
	}
	return style.Font.Size
}

func styleFontColor(style *excelize.Style) string {
	if style == nil || style.Font == nil {
		return ""
	}
	return style.Font.Color
}

func styleAlignmentCentered(style *excelize.Style) bool {
	return strings.EqualFold(styleAlignmentHorizontal(style), "center")
}

func styleAlignmentHorizontal(style *excelize.Style) string {
	if style == nil || style.Alignment == nil {
		return ""
	}
	return style.Alignment.Horizontal
}

func styleAlignmentVertical(style *excelize.Style) string {
	if style == nil || style.Alignment == nil {
		return ""
	}
	return style.Alignment.Vertical
}

func styleFillType(style *excelize.Style) string {
	if style == nil {
		return ""
	}
	return style.Fill.Type
}

func styleFillColor(style *excelize.Style) string {
	if style == nil || len(style.Fill.Color) == 0 {
		return ""
	}
	return style.Fill.Color[0]
}

func borderStyle(style *excelize.Style, borderType string) map[string]any {
	if style == nil {
		return map[string]any{"style": 0, "color": ""}
	}
	for _, border := range style.Border {
		if border.Type == borderType {
			return map[string]any{"style": border.Style, "color": border.Color}
		}
	}
	return map[string]any{"style": 0, "color": ""}
}

func semanticKey(semanticType, numberFormat string) string {
	payload, _ := json.Marshal(semanticBucket{NFS: numberFormat, Type: semanticType})
	return string(payload)
}

func toColumnLetters(cols []int) []string {
	letters := make([]string, 0, len(cols))
	for _, col := range cols {
		name, err := excelize.ColumnNumberToName(col)
		if err == nil {
			letters = append(letters, name)
		}
	}
	return letters
}

func jsonSize(v any) int {
	payload, _ := json.Marshal(v)
	return len(payload)
}

func mustCellName(col, row int) string {
	name, err := excelize.CoordinatesToCellName(col, row)
	if err != nil {
		return ""
	}
	return name
}

func sortedKeys(items map[int]struct{}) []int {
	keys := make([]int, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Ints(keys)
	return keys
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for idx := range a {
		if a[idx] != b[idx] {
			return false
		}
	}
	return true
}

func isNumericString(value string) bool {
	trimmed := strings.TrimSpace(strings.ReplaceAll(value, ",", ""))
	if trimmed == "" {
		return false
	}
	_, err := strconv.ParseFloat(trimmed, 64)
	return err == nil
}

func mathMod(a, b float64) float64 {
	return a - float64(int64(a/b))*b
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func reportProgress(progress func(ProgressUpdate), update ProgressUpdate) {
	if progress != nil {
		progress(update)
	}
}

func sheetPercent(completed, total, start int) int {
	if total <= 0 {
		return start
	}
	if completed < 0 {
		completed = 0
	}
	if completed > total {
		completed = total
	}
	return start + int(float64(84-start)*(float64(completed)/float64(total)))
}
