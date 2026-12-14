package notes

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"studyhub/internal/ai"
)

// AIOptions configures optional model/source/brand routing for AI note operations.
type AIOptions struct {
	Model  string
	Source string
	Brand  string
}

// GeneratedNote represents structured note output produced by the AI.
type GeneratedNote struct {
	Title       string `json:"title"`
	Content     string `json:"content"`
	GeneratedBy string `json:"generated_by,omitempty"`
}

// GenerateNoteFromFiles asks the AI to read extracted text from uploaded file(s)
// and convert them into well-structured study notes.
func GenerateNoteFromFiles(ctx context.Context, client *ai.Client, files []ExtractedFile, customTitle, instructions string, opts AIOptions) (*GeneratedNote, error) {
	if client == nil {
		return nil, fmt.Errorf("AI client is not configured")
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("at least one file is required")
	}

	var sourceBuf strings.Builder
	for i, f := range files {
		if i > 0 {
			sourceBuf.WriteString("\n\n")
		}
		sourceBuf.WriteString(fmt.Sprintf("=== File: %s ===\n", f.Filename))
		sourceBuf.WriteString(f.Text)
	}
	sourceText := truncateRunes(sourceBuf.String(), MaxPromptSourceChars)

	fallbackTitle := strings.TrimSpace(customTitle)
	if fallbackTitle == "" {
		base := strings.TrimSuffix(files[0].Filename, filepath.Ext(files[0].Filename))
		if len(files) > 1 {
			fallbackTitle = fmt.Sprintf("%s (+%d files) Notes", base, len(files)-1)
		} else {
			fallbackTitle = base + " Notes"
		}
	}

	systemPrompt := `You are an academic study-notes assistant. Read the student's uploaded file content and transform it into clear, comprehensive, well-structured Markdown study notes.
Return ONLY valid JSON with no markdown code fences around the JSON and no extra commentary.
Schema:
{
  "title": "Concise descriptive title for the study notes",
  "content": "Structured Markdown study notes with headings (##), bullet points, bold key terms, examples/formulas where relevant, and a short summary."
}
Rules:
- Stay faithful to the uploaded source material; do not invent unrelated facts.
- Use clean Markdown inside "content" (use \n for newlines inside the JSON string).
- Follow any extra student instructions carefully.`

	var userBuf strings.Builder
	userBuf.WriteString("Convert the following uploaded study material into organized study notes.\n")
	if strings.TrimSpace(customTitle) != "" {
		userBuf.WriteString("Preferred title: " + strings.TrimSpace(customTitle) + "\n")
	}
	if strings.TrimSpace(instructions) != "" {
		userBuf.WriteString("Student instructions: " + strings.TrimSpace(instructions) + "\n")
	}
	userBuf.WriteString("\nUploaded file content:\n")
	userBuf.WriteString(sourceText)
	userBuf.WriteString("\n\nReturn ONLY a valid JSON object matching {\"title\":\"...\",\"content\":\"...\"}.")

	winner, raw, err := client.CompleteJSONWithOptions(
		ctx, systemPrompt, userBuf.String(), 0.3,
		opts.Model, opts.Source, opts.Brand,
		func(b []byte) error {
			var candidate GeneratedNote
			if err := json.Unmarshal(b, &candidate); err != nil {
				return err
			}
			return validateGeneratedNote(&candidate, fallbackTitle)
		},
	)
	if err != nil {
		return nil, err
	}

	var gen GeneratedNote
	if err := json.Unmarshal(raw, &gen); err != nil {
		return nil, err
	}
	if err := validateGeneratedNote(&gen, fallbackTitle); err != nil {
		return nil, err
	}
	if strings.TrimSpace(customTitle) != "" {
		gen.Title = strings.TrimSpace(customTitle)
	}
	gen.GeneratedBy = winner
	return &gen, nil
}

// EditNoteWithPrompt asks the AI to revise an existing note according to the student's prompt.
func EditNoteWithPrompt(ctx context.Context, client *ai.Client, currentTitle, currentContent, prompt, sourceContext string, opts AIOptions) (*GeneratedNote, error) {
	if client == nil {
		return nil, fmt.Errorf("AI client is not configured")
	}

	systemPrompt := `You are an academic study-notes editor. Revise the student's existing notes according to their prompt.
Return ONLY valid JSON with no markdown code fences around the JSON and no extra commentary.
Schema:
{
  "title": "Updated or preserved note title",
  "content": "Complete updated Markdown note content"
}
Rules:
- Apply the student's requested edits accurately while keeping existing useful information unless asked to shorten, replace, or remove it.
- Return the full updated note in "content" (not just a partial diff).
- Use clean Markdown inside "content" (use \n for newlines inside the JSON string).`

	var userBuf strings.Builder
	userBuf.WriteString("Edit instruction from student:\n")
	userBuf.WriteString(strings.TrimSpace(prompt))
	userBuf.WriteString("\n\nCurrent note title: " + currentTitle)
	userBuf.WriteString("\n\nCurrent note content:\n")
	userBuf.WriteString(truncateRunes(currentContent, MaxPromptSourceChars))

	if strings.TrimSpace(sourceContext) != "" {
		userBuf.WriteString("\n\nReference material from uploaded file(s):\n")
		userBuf.WriteString(truncateRunes(sourceContext, MaxPromptSourceChars/2))
	}

	userBuf.WriteString("\n\nReturn ONLY a valid JSON object matching {\"title\":\"...\",\"content\":\"...\"}.")

	winner, raw, err := client.CompleteJSONWithOptions(
		ctx, systemPrompt, userBuf.String(), 0.3,
		opts.Model, opts.Source, opts.Brand,
		func(b []byte) error {
			var candidate GeneratedNote
			if err := json.Unmarshal(b, &candidate); err != nil {
				return err
			}
			return validateGeneratedNote(&candidate, currentTitle)
		},
	)
	if err != nil {
		return nil, err
	}

	var gen GeneratedNote
	if err := json.Unmarshal(raw, &gen); err != nil {
		return nil, err
	}
	if err := validateGeneratedNote(&gen, currentTitle); err != nil {
		return nil, err
	}
	gen.GeneratedBy = winner
	return &gen, nil
}

func validateGeneratedNote(gen *GeneratedNote, fallbackTitle string) error {
	gen.Title = strings.TrimSpace(gen.Title)
	gen.Content = strings.TrimSpace(gen.Content)
	if gen.Title == "" {
		gen.Title = strings.TrimSpace(fallbackTitle)
	}
	if gen.Title == "" {
		gen.Title = "Study Notes"
	}
	if len([]rune(gen.Title)) > 160 {
		gen.Title = string([]rune(gen.Title)[:160])
	}
	if gen.Content == "" {
		return fmt.Errorf("AI returned empty note content")
	}
	return nil
}
