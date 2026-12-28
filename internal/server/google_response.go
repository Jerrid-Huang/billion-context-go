package server

import "billioncontext/internal/jsonkit"

// googleUpstreamFunctionCall is the response-side functionCall object of a
// Gemini part. Args keeps the raw JSON so the pipeline can hand it to ACP
// calls without re-encoding.
type googleUpstreamFunctionCall struct {
	Name *string
	Args jsonkit.RawMessage
	ID   *string
}

// googleUpstreamPart is the response-side subset of a Gemini part used by
// the server: tool-loop decisions need functionCall, and streaming replay
// keeps the other visible fields as decoded values.
type googleUpstreamPart struct {
	Text             *string
	Thought          *bool
	ThoughtSignature *string
	FunctionCall     *googleUpstreamFunctionCall
}

// googleUpstreamContent is the response-side subset of a Gemini content
// object (candidates[].content).
type googleUpstreamContent struct {
	Role  *string
	Parts []googleUpstreamPart
}

// responseString mirrors the old wire binding: JSON null decodes to the
// empty string, strings decode normally, and every other JSON kind is
// ignored.
func responseString(src []byte, doc jsonkit.Value) (string, bool) {
	var s string
	if jsonkit.BindValue(src, doc, &s, false) != nil {
		return "", false
	}
	return s, true
}

func responseBool(src []byte, doc jsonkit.Value) (bool, bool) {
	var b bool
	if jsonkit.BindValue(src, doc, &b, false) != nil {
		return false, false
	}
	return b, true
}

func (c *googleUpstreamFunctionCall) unmarshalValue(src []byte, doc jsonkit.Value) {
	*c = googleUpstreamFunctionCall{}
	if doc.Kind != jsonkit.KindObject {
		return
	}
	for _, field := range doc.Object {
		switch field.Key {
		case "name":
			if s, ok := responseString(src, field.Value); ok {
				c.Name = &s
			} else {
				c.Name = nil
			}
		case "args":
			c.Args = jsonkit.RawOf(src, field.Value, false)
		case "id":
			if s, ok := responseString(src, field.Value); ok {
				c.ID = &s
			} else {
				c.ID = nil
			}
		}
	}
}

func (c *googleUpstreamFunctionCall) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	c.unmarshalValue(data, doc)
	return nil
}

func (p *googleUpstreamPart) unmarshalValue(src []byte, doc jsonkit.Value) {
	*p = googleUpstreamPart{}
	if doc.Kind != jsonkit.KindObject {
		return
	}
	for _, field := range doc.Object {
		switch field.Key {
		case "text":
			if s, ok := responseString(src, field.Value); ok {
				p.Text = &s
			} else {
				p.Text = nil
			}
		case "thought":
			if b, ok := responseBool(src, field.Value); ok {
				p.Thought = &b
			} else {
				p.Thought = nil
			}
		case "thoughtSignature":
			if s, ok := responseString(src, field.Value); ok {
				p.ThoughtSignature = &s
			} else {
				p.ThoughtSignature = nil
			}
		case "functionCall":
			if field.Value.Kind == jsonkit.KindObject {
				var call googleUpstreamFunctionCall
				call.unmarshalValue(src, field.Value)
				p.FunctionCall = &call
			} else {
				p.FunctionCall = nil
			}
		}
	}
}

func (p *googleUpstreamPart) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	p.unmarshalValue(data, doc)
	return nil
}

func (c *googleUpstreamContent) unmarshalValue(src []byte, doc jsonkit.Value) {
	*c = googleUpstreamContent{}
	if doc.Kind != jsonkit.KindObject {
		return
	}
	for _, field := range doc.Object {
		switch field.Key {
		case "role":
			if s, ok := responseString(src, field.Value); ok {
				c.Role = &s
			} else {
				c.Role = nil
			}
		case "parts":
			if field.Value.Kind == jsonkit.KindArray {
				parts := make([]googleUpstreamPart, 0, len(field.Value.Array))
				for _, elem := range field.Value.Array {
					var part googleUpstreamPart
					part.unmarshalValue(src, elem)
					parts = append(parts, part)
				}
				c.Parts = parts
			} else {
				c.Parts = nil
			}
		}
	}
}

func (c *googleUpstreamContent) UnmarshalJSON(data []byte) error {
	doc, err := jsonkit.ParseBytes(data)
	if err != nil {
		return err
	}
	c.unmarshalValue(data, doc)
	return nil
}
