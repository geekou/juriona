package httpapi

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	maxTemplateDocumentBytes = 1 << 20
	templateDOCXMIME         = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
)

type templateDocument struct {
	FontFamily  string              `json:"fontFamily,omitempty"`
	FontSize    int                 `json:"fontSize,omitempty"`
	LineSpacing int                 `json:"lineSpacing,omitempty"`
	LineNumbers bool                `json:"lineNumbers,omitempty"`
	Paragraphs  []templateParagraph `json:"paragraphs"`
}

type templateParagraph struct {
	Alignment     string        `json:"alignment,omitempty"`
	SpacingBefore int           `json:"spacingBefore,omitempty"`
	SpacingAfter  int           `json:"spacingAfter,omitempty"`
	LineSpacing   int           `json:"lineSpacing,omitempty"`
	Runs          []templateRun `json:"runs"`
}

type templateRun struct {
	Text       string `json:"text"`
	FontFamily string `json:"fontFamily,omitempty"`
	FontSize   int    `json:"fontSize,omitempty"`
	Bold       bool   `json:"bold,omitempty"`
}

type storedTemplateDocument struct {
	Format   string           `json:"format"`
	Document templateDocument `json:"document"`
}

func storeTemplateDocument(document *templateDocument) (string, error) {
	data, err := json.Marshal(storedTemplateDocument{Format: "juriona-docx-v1", Document: *document})
	return string(data), err
}

func loadTemplateDocument(value string) (*templateDocument, string) {
	var stored storedTemplateDocument
	if json.Unmarshal([]byte(value), &stored) == nil && stored.Format == "juriona-docx-v1" {
		document := stored.Document
		if normalizeTemplateDocument(&document) == nil {
			return &document, templateDocumentText(&document)
		}
	}
	document := documentFromPlainText(value)
	if normalizeTemplateDocument(document) != nil {
		return nil, value
	}
	return document, templateDocumentText(document)
}

func documentFromTemplateInput(content string, document *templateDocument) (*templateDocument, string, error) {
	if document == nil {
		document = documentFromPlainText(content)
	}
	if err := normalizeTemplateDocument(document); err != nil {
		return nil, "", err
	}
	return document, templateDocumentText(document), nil
}

func documentFromPlainText(content string) *templateDocument {
	content = strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(content, "\n")
	document := &templateDocument{Paragraphs: make([]templateParagraph, 0, len(lines))}
	for _, line := range lines {
		document.Paragraphs = append(document.Paragraphs, templateParagraph{Runs: []templateRun{{Text: line}}})
	}
	return document
}

func normalizeTemplateDocument(document *templateDocument) error {
	if document == nil || len(document.Paragraphs) == 0 || len(document.Paragraphs) > 2000 {
		return fmt.Errorf("document must contain between 1 and 2000 paragraphs")
	}
	if document.FontFamily == "" {
		document.FontFamily = "宋体"
	}
	if err := validateTemplateFont(document.FontFamily); err != nil {
		return err
	}
	if document.FontSize == 0 {
		document.FontSize = 12
	}
	if document.FontSize < 8 || document.FontSize > 72 {
		return fmt.Errorf("fontSize must be between 8 and 72 points")
	}
	if document.LineSpacing == 0 {
		document.LineSpacing = 100
	}
	if document.LineSpacing < 50 || document.LineSpacing > 300 {
		return fmt.Errorf("lineSpacing must be between 50 and 300 percent")
	}
	var total int
	for paragraphIndex := range document.Paragraphs {
		paragraph := &document.Paragraphs[paragraphIndex]
		if paragraph.Alignment != "" && paragraph.Alignment != "left" && paragraph.Alignment != "center" && paragraph.Alignment != "right" && paragraph.Alignment != "justify" {
			return fmt.Errorf("paragraph alignment must be left, center, right or justify")
		}
		if paragraph.SpacingBefore < 0 || paragraph.SpacingBefore > 72 || paragraph.SpacingAfter < 0 || paragraph.SpacingAfter > 72 {
			return fmt.Errorf("paragraph spacing must be between 0 and 72 points")
		}
		if paragraph.LineSpacing == 0 {
			paragraph.LineSpacing = document.LineSpacing
		}
		if paragraph.LineSpacing < 50 || paragraph.LineSpacing > 300 {
			return fmt.Errorf("paragraph lineSpacing must be between 50 and 300 percent")
		}
		if len(paragraph.Runs) > 2000 {
			return fmt.Errorf("a paragraph may contain at most 2000 text runs")
		}
		for runIndex := range paragraph.Runs {
			run := &paragraph.Runs[runIndex]
			total += len(run.Text)
			if total > maxTemplateDocumentBytes || !validXMLText(run.Text) {
				return fmt.Errorf("document text exceeds 1 MiB or contains invalid XML characters")
			}
			if run.FontFamily != "" {
				if err := validateTemplateFont(run.FontFamily); err != nil {
					return err
				}
			}
			if run.FontSize != 0 && (run.FontSize < 8 || run.FontSize > 72) {
				return fmt.Errorf("run fontSize must be between 8 and 72 points")
			}
		}
	}
	if total == 0 {
		return fmt.Errorf("document content is required")
	}
	return nil
}

func validateTemplateFont(font string) error {
	if !utf8.ValidString(font) || len([]rune(font)) > 64 || strings.TrimSpace(font) == "" {
		return fmt.Errorf("fontFamily must contain 1 to 64 characters")
	}
	for _, character := range font {
		if character < 0x20 || character == 0x7f || character == '<' || character == '>' || character == '&' || character == '"' || character == '\'' {
			return fmt.Errorf("fontFamily contains an invalid character")
		}
	}
	return nil
}

func validXMLText(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	if err := xml.EscapeText(io.Discard, []byte(value)); err != nil {
		return false
	}
	for _, character := range value {
		if character != '\t' && character != '\n' && character != '\r' && (character < 0x20 || character == 0xfffe || character == 0xffff) {
			return false
		}
	}
	return true
}

func templateDocumentText(document *templateDocument) string {
	paragraphs := make([]string, 0, len(document.Paragraphs))
	for _, paragraph := range document.Paragraphs {
		var text strings.Builder
		for _, run := range paragraph.Runs {
			text.WriteString(run.Text)
		}
		paragraphs = append(paragraphs, text.String())
	}
	return strings.Join(paragraphs, "\n")
}

func renderTemplateDOCX(document *templateDocument) ([]byte, error) {
	if err := normalizeTemplateDocument(document); err != nil {
		return nil, err
	}
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	parts := []struct {
		name string
		data string
	}{
		{"[Content_Types].xml", templateContentTypesXML},
		{"_rels/.rels", templateRootRelationshipsXML},
		{"word/document.xml", templateDocumentXML(document)},
		{"word/styles.xml", templateStylesXML},
		{"word/_rels/document.xml.rels", templateDocumentRelationshipsXML},
	}
	for _, part := range parts {
		file, err := writer.Create(part.name)
		if err != nil {
			return nil, err
		}
		if _, err := file.Write([]byte(part.data)); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

const templateContentTypesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
<Default Extension="xml" ContentType="application/xml"/>
<Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
<Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>
</Types>`

const templateRootRelationshipsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>
</Relationships>`

const templateDocumentRelationshipsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rIdStyles" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>
</Relationships>`

const templateStylesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:docDefaults>
<w:rPrDefault><w:rPr><w:rFonts w:ascii="宋体" w:hAnsi="宋体" w:eastAsia="宋体" w:cs="宋体"/><w:sz w:val="24"/><w:szCs w:val="24"/></w:rPr></w:rPrDefault>
<w:pPrDefault><w:pPr><w:spacing w:after="0" w:line="240" w:lineRule="auto"/></w:pPr></w:pPrDefault>
</w:docDefaults></w:styles>`

func templateDocumentXML(document *templateDocument) string {
	var xmlBody strings.Builder
	xmlBody.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	xmlBody.WriteString(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`)
	for _, paragraph := range document.Paragraphs {
		xmlBody.WriteString(`<w:p>`)
		writeTemplateParagraphProperties(&xmlBody, paragraph)
		for _, run := range paragraph.Runs {
			writeTemplateRun(&xmlBody, document, run)
		}
		xmlBody.WriteString(`</w:p>`)
	}
	xmlBody.WriteString(`<w:sectPr><w:pgSz w:w="11906" w:h="16838"/><w:pgMar w:top="1440" w:right="1440" w:bottom="1440" w:left="1440" w:header="720" w:footer="720" w:gutter="0"/>`)
	if document.LineNumbers {
		xmlBody.WriteString(`<w:lnNumType w:countBy="1" w:restart="continuous" w:distance="360"/>`)
	}
	xmlBody.WriteString(`</w:sectPr></w:body></w:document>`)
	return xmlBody.String()
}

func writeTemplateParagraphProperties(output *strings.Builder, paragraph templateParagraph) {
	if paragraph.Alignment == "" && paragraph.SpacingBefore == 0 && paragraph.SpacingAfter == 0 && paragraph.LineSpacing == 100 {
		return
	}
	output.WriteString(`<w:pPr>`)
	if paragraph.Alignment != "" {
		output.WriteString(`<w:jc w:val="` + paragraph.Alignment + `"/>`)
	}
	if paragraph.SpacingBefore != 0 || paragraph.SpacingAfter != 0 || paragraph.LineSpacing != 100 {
		fmt.Fprintf(output, `<w:spacing w:before="%d" w:after="%d" w:line="%d" w:lineRule="auto"/>`, paragraph.SpacingBefore*20, paragraph.SpacingAfter*20, paragraph.LineSpacing*240/100)
	}
	output.WriteString(`</w:pPr>`)
}

func writeTemplateRun(output *strings.Builder, document *templateDocument, run templateRun) {
	fontFamily := document.FontFamily
	if run.FontFamily != "" {
		fontFamily = run.FontFamily
	}
	fontSize := document.FontSize
	if run.FontSize != 0 {
		fontSize = run.FontSize
	}
	output.WriteString(`<w:r><w:rPr><w:rFonts w:ascii="`)
	writeXMLEscaped(output, fontFamily)
	output.WriteString(`" w:hAnsi="`)
	writeXMLEscaped(output, fontFamily)
	output.WriteString(`" w:eastAsia="`)
	writeXMLEscaped(output, fontFamily)
	output.WriteString(`" w:cs="`)
	writeXMLEscaped(output, fontFamily)
	fmt.Fprintf(output, `"/><w:sz w:val="%d"/><w:szCs w:val="%d"/>`, fontSize*2, fontSize*2)
	if run.Bold {
		output.WriteString(`<w:b/><w:bCs/>`)
	}
	output.WriteString(`</w:rPr>`)
	writeTemplateRunText(output, run.Text)
	output.WriteString(`</w:r>`)
}

func writeTemplateRunText(output *strings.Builder, text string) {
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\n")
	for lineIndex, line := range lines {
		segments := strings.Split(line, "\t")
		for index, segment := range segments {
			if segment != "" {
				output.WriteString(`<w:t xml:space="preserve">`)
				writeXMLEscaped(output, segment)
				output.WriteString(`</w:t>`)
			}
			if index < len(segments)-1 {
				output.WriteString(`<w:tab/>`)
			}
		}
		if lineIndex < len(lines)-1 {
			output.WriteString(`<w:br/>`)
		}
	}
}

func writeXMLEscaped(output *strings.Builder, value string) {
	_ = xml.EscapeText(output, []byte(value))
}
