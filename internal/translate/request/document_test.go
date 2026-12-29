package request_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/hughescr/utraque/internal/anthropic/schema"
	"github.com/hughescr/utraque/internal/codex/schema"
	"github.com/hughescr/utraque/internal/translate/request"
)

func TestDocumentTranslation(t *testing.T) {
	const pdfData = "data:application/pdf;base64,JVBERi0="
	cases := []struct {
		name          string
		fields        string // Anthropic document fields other than type
		parts         []cschema.ContentPart
		dropReason    string
		droppedImages []string
	}{
		{
			name:   "inline PDF without title",
			fields: `,"source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}`,
			parts:  []cschema.ContentPart{{Type: "input_file", Filename: "document.pdf", FileData: pdfData}},
		},
		{
			name:   "inline PDF with title and context",
			fields: `,"title":"Report","context":"Q2 results","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}`,
			parts: []cschema.ContentPart{
				cschema.InputText("Document title: Report\nDocument context: Q2 results"),
				{Type: "input_file", Filename: "Report.pdf", FileData: pdfData},
			},
		},
		{
			name:   "inline PDF with existing extension and omitted source type",
			fields: `,"title":"Report.PDF","source":{"media_type":"application/pdf","data":"JVBERi0="}`,
			parts: []cschema.ContentPart{
				cschema.InputText("Document title: Report.PDF"),
				{Type: "input_file", Filename: "Report.PDF", FileData: pdfData},
			},
		},
		{
			name:   "URL",
			fields: `,"source":{"type":"url","url":"https://example.invalid/report.pdf"}`,
			parts:  []cschema.ContentPart{{Type: "input_file", FileURL: "https://example.invalid/report.pdf"}},
		},
		{
			name:   "text and context without title",
			fields: `,"context":"Read first","source":{"type":"text","media_type":"text/plain","data":"A paragraph."}`,
			parts:  []cschema.ContentPart{cschema.InputText("Document context: Read first"), cschema.InputText("A paragraph.")},
		},
		{
			name:   "mixed content in order",
			fields: `,"source":{"type":"content","content":[{"type":"text","text":"A chart."},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aW1hZ2U="}},{"type":"text","text":"End."}]}`,
			parts: []cschema.ContentPart{
				cschema.InputText("A chart."), cschema.InputImage("data:image/png;base64,aW1hZ2U="), cschema.InputText("End."),
			},
		},
		{
			name:          "content with dropped image",
			fields:        `,"source":{"type":"content","content":[{"type":"image","source":{"type":"base64","data":"aW1hZ2U="}},{"type":"text","text":"Caption retained."}]}`,
			parts:         []cschema.ContentPart{cschema.InputText("[image not delivered]"), cschema.InputText("Caption retained.")},
			droppedImages: []string{request.DroppedImageEmptyMediaType},
		},
		{
			name:          "content with image the backend cannot read",
			fields:        `,"source":{"type":"content","content":[{"type":"text","text":"Before."},{"type":"image","source":{"type":"file","file_id":"file_02"}}]}`,
			parts:         []cschema.ContentPart{cschema.InputText("Before."), cschema.InputText("[image not delivered]")},
			droppedImages: []string{request.DroppedImageUnsupportedSource},
		},
		{
			name:          "content with image whose URL is empty",
			fields:        `,"source":{"type":"content","content":[{"type":"image","source":{"type":"url","url":""}},{"type":"text","text":"After."}]}`,
			parts:         []cschema.ContentPart{cschema.InputText("[image not delivered]"), cschema.InputText("After.")},
			droppedImages: []string{request.DroppedImageUnsupportedSource},
		},
		{
			name:       "empty text",
			fields:     `,"source":{"type":"text","media_type":"text/plain","data":""}`,
			dropReason: "its text is empty",
		},
		{
			name:       "content holding only empty text",
			fields:     `,"source":{"type":"content","content":""}`,
			dropReason: "none of its content can be sent",
		},
		{
			name:       "file ID inaccessible to Codex",
			fields:     `,"title":"Upload","context":"Reference","source":{"type":"file","file_id":"file_01"}`,
			parts:      []cschema.ContentPart{cschema.InputText("Document title: Upload\nDocument context: Reference")},
			dropReason: `source type "file" is not supported`,
		},
		{
			name:       "empty data",
			fields:     `,"source":{"type":"base64","media_type":"application/pdf","data":""}`,
			dropReason: "its data is empty",
		},
		{
			name:       "non-PDF base64",
			fields:     `,"source":{"type":"base64","media_type":"text/plain","data":"dGV4dA=="}`,
			dropReason: `media type "text/plain" is not supported`,
		},
		{
			name:       "missing source",
			dropReason: "it has no source",
		},
		{
			name:       "empty URL",
			fields:     `,"source":{"type":"url"}`,
			dropReason: "its URL is empty",
		},
		{
			name:          "content with nothing sendable",
			fields:        `,"source":{"type":"content","content":[{"type":"image","source":{"type":"base64","data":"aW1hZ2U="}}]}`,
			dropReason:    "none of its content can be sent",
			droppedImages: []string{request.DroppedImageEmptyMediaType},
		},
		{
			name:       "empty content",
			fields:     `,"source":{"type":"content","content":[]}`,
			dropReason: "its content is empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var document aschema.ContentBlock
			if err := json.Unmarshal([]byte(`{"type":"document"`+tc.fields+`}`), &document); err != nil {
				t.Fatalf("decode document: %v", err)
			}
			parts := tc.parts
			var dropped []string
			if tc.dropReason != "" {
				parts = append(parts, cschema.InputText("[document not delivered: "+tc.dropReason+"]"))
				dropped = []string{"document: " + tc.dropReason}
			}

			const callID = "toolu_fetch"
			const resultText = "Fetch completed."
			const attachmentNote = "[1 document(s) provided in the following user message]"
			wantTool := []cschema.InputItem{cschema.FunctionCall(callID, "Fetch", "{}")}
			if tc.dropReason == "" {
				wantTool = append(wantTool, cschema.FunctionCallOutput(callID, resultText+"\n\n"+attachmentNote),
					cschema.MessageItem(aschema.RoleUser, parts...))
			} else {
				text := []string{resultText}
				for _, part := range parts {
					text = append(text, part.Text)
				}
				wantTool = append(wantTool, cschema.FunctionCallOutput(callID, strings.Join(text, "\n\n")))
			}

			placements := []struct {
				name     string
				messages []aschema.Message
				want     []cschema.InputItem
			}{
				{
					name:     "user message",
					messages: []aschema.Message{{Role: aschema.RoleUser, Content: contentOf(document)}},
					want:     []cschema.InputItem{cschema.MessageItem(aschema.RoleUser, parts...)},
				},
				{
					name: "tool result",
					messages: []aschema.Message{
						{Role: aschema.RoleAssistant, Content: contentOf(aschema.ContentBlock{Type: aschema.BlockToolUse, ID: callID, Name: "Fetch"})},
						{Role: aschema.RoleUser, Content: contentOf(aschema.ContentBlock{
							Type: aschema.BlockToolResult, ToolUseID: callID, Content: contentOf(aschema.TextBlock(resultText), document),
						})},
					},
					want: wantTool,
				},
			}
			for _, placement := range placements {
				t.Run(placement.name, func(t *testing.T) {
					cfg := defaultCase()
					out, meta, err := request.Translate(&aschema.MessagesRequest{Messages: placement.messages}, cfg.dec, cfg.model, cfg.opts)
					if err != nil {
						t.Fatalf("translate: %v", err)
					}
					if !reflect.DeepEqual(out.Input, placement.want) {
						t.Errorf("input = %+v, want %+v", out.Input, placement.want)
					}
					if !reflect.DeepEqual(meta.DroppedDocuments, dropped) {
						t.Errorf("dropped documents = %v, want %v", meta.DroppedDocuments, dropped)
					}
					if !reflect.DeepEqual(meta.DroppedImages, tc.droppedImages) {
						t.Errorf("dropped images = %v, want %v", meta.DroppedImages, tc.droppedImages)
					}
				})
			}
		})
	}
}
