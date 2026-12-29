package request

import (
	"fmt"
	"strings"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/codex/schema"
)

// mediaTypePDF is the only media type the Messages API accepts for a base64
// document.
const mediaTypePDF = "application/pdf"

// defaultPDFName is sent when a document block has no title: the Responses API
// takes a filename beside inline file data.
const defaultPDFName = "document.pdf"

// documentParts renders one Anthropic document block as Responses input parts:
//
//   - a base64 PDF becomes an input_file carrying a data URL;
//   - a url source becomes an input_file the backend fetches;
//   - a text source becomes input_text;
//   - a content source becomes the text and images it holds.
//
// The title and context, which the client wrote for the model, precede it as
// text. A document that cannot be sent is replaced by a note the model reads,
// so it can say that it did not see the file instead of answering as if there
// were none; dropped then holds the reason ("" when the document was sent). An
// image in a content source that cannot be sent leaves a note in its place and
// a reason in droppedImages, and the rest of the document is still sent.
func documentParts(blk aschema.ContentBlock) (parts []cschema.ContentPart, dropped string, droppedImages []string) {
	parts = documentHeader(blk)
	src := blk.Source
	if src == nil {
		return undelivered(parts, "it has no source")
	}
	switch src.Type {
	case "base64", "":
		switch {
		case src.Data == "":
			return undelivered(parts, "its data is empty")
		case src.MediaType != mediaTypePDF:
			return undelivered(parts, fmt.Sprintf("media type %q is not supported", src.MediaType))
		}
		return append(parts, cschema.InputFile(pdfName(blk.Title), "data:"+mediaTypePDF+";base64,"+src.Data)), "", nil
	case "url":
		if src.URL == "" {
			return undelivered(parts, "its URL is empty")
		}
		return append(parts, cschema.InputFileURL(src.URL)), "", nil
	case "text":
		if src.Data == "" {
			return undelivered(parts, "its text is empty")
		}
		return append(parts, cschema.InputText(src.Data)), "", nil
	case "content":
		if src.Content.IsEmpty() {
			return undelivered(parts, "its content is empty")
		}
		var held []cschema.ContentPart
		sent := false
		for _, b := range src.Content.Blocks {
			switch b.Type {
			case aschema.BlockText:
				if b.Text != "" { // the API refuses an input_text with no text
					held = append(held, cschema.InputText(b.Text))
					sent = true
				}
			case aschema.BlockImage:
				url, drop, err := imageURL(b.Source)
				switch {
				case drop:
					droppedImages = append(droppedImages, DroppedImageEmptyMediaType)
				case err != nil || url == "":
					droppedImages = append(droppedImages, DroppedImageUnsupportedSource)
				default:
					held = append(held, cschema.InputImage(url))
					sent = true
					continue
				}
				held = append(held, cschema.InputText("[image not delivered]"))
			}
		}
		if !sent {
			parts, dropped, _ = undelivered(parts, "none of its content can be sent")
			return parts, dropped, droppedImages
		}
		return append(parts, held...), "", droppedImages
	default:
		// A "file" source names an upload held by Anthropic, which the Codex
		// backend cannot read.
		return undelivered(parts, fmt.Sprintf("source type %q is not supported", src.Type))
	}
}

// undelivered appends the note that stands in for a document that is not sent.
func undelivered(parts []cschema.ContentPart, reason string) ([]cschema.ContentPart, string, []string) {
	note := cschema.InputText(fmt.Sprintf("[document not delivered: %s]", reason))
	return append(parts, note), "document: " + reason, nil
}

func documentHeader(blk aschema.ContentBlock) []cschema.ContentPart {
	var lines []string
	if blk.Title != "" {
		lines = append(lines, "Document title: "+blk.Title)
	}
	if blk.Context != "" {
		lines = append(lines, "Document context: "+blk.Context)
	}
	if len(lines) == 0 {
		return nil
	}
	return []cschema.ContentPart{cschema.InputText(strings.Join(lines, "\n"))}
}

// pdfName is the filename for a PDF with the given title. The extension is what
// tells the API how to parse the file.
func pdfName(title string) string {
	switch {
	case title == "":
		return defaultPDFName
	case strings.HasSuffix(strings.ToLower(title), ".pdf"):
		return title
	default:
		return title + ".pdf"
	}
}
