package server

import (
	"billioncontext/internal/jsonkit"

	"billioncontext/internal/wire/google"
	"billioncontext/internal/wire/openai"
)

func openAIImageCarrier(text string, image *toolImage) openai.OpenAIMessage {
	textPart, _ := jsonkit.Marshal(map[string]string{"type": "text", "text": text})
	imagePart, _ := jsonkit.Marshal(map[string]any{
		"type": "image_url",
		"image_url": map[string]string{
			"url": "data:" + image.MediaType + ";base64," + image.Base64,
		},
	})
	return openai.OpenAIMessage{
		Role: "user",
		Content: openai.OpenAIContent{
			IsArray: true,
			Parts: []openai.OpenAIContentPart{
				{Raw: textPart},
				{Raw: imagePart},
			},
		},
	}
}

func responsesImageCarrier(callID, text string, image *toolImage) jsonkit.RawMessage {
	raw, _ := jsonkit.Marshal(map[string]any{
		"type": "message",
		"id":   "acp_imgnote_" + callID,
		"role": "user",
		"content": []any{
			map[string]string{"type": "input_text", "text": text},
			map[string]any{
				"type":      "input_image",
				"image_url": "data:" + image.MediaType + ";base64," + image.Base64,
			},
		},
	})
	return raw
}

func googleImagePart(image *toolImage) google.GooglePart {
	mimeType := image.MediaType
	data := image.Base64
	return google.GooglePart{
		InlineData: &google.GoogleInlineData{MimeType: &mimeType, Data: &data},
	}
}
