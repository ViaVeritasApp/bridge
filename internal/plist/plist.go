// Package plist decodes the XML property lists macOS tools print, into
// map[string]any, []any, string, int64, uint64, float64, bool, time.Time and
// []byte. It builds on every system, so what parses them is tested anywhere.
package plist

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"strconv"
	"strings"
	"time"
)

// Decode reads an XML property list into its value.
func Decode(data []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if start, ok := tok.(xml.StartElement); ok && start.Name.Local != "plist" {
			return value(dec, start)
		}
	}
}

func value(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		m := map[string]any{}
		key, haveKey := "", false
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				if t.Name.Local == "key" {
					if key, err = charData(dec); err != nil {
						return nil, err
					}
					haveKey = true
					continue
				}
				v, err := value(dec, t)
				if err != nil {
					return nil, err
				}
				if haveKey {
					m[key] = v
					haveKey = false
				}
			case xml.EndElement:
				return m, nil
			}
		}
	case "array":
		list := []any{}
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				v, err := value(dec, t)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			case xml.EndElement:
				return list, nil
			}
		}
	case "true", "false":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return start.Name.Local == "true", nil
	}
	text, err := charData(dec)
	if err != nil {
		return nil, err
	}
	text = strings.TrimSpace(text)
	switch start.Name.Local {
	case "string":
		return text, nil
	case "integer":
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n, nil
		}
		if n, err := strconv.ParseUint(text, 10, 64); err == nil {
			return n, nil
		}
		return nil, nil
	case "real":
		f, _ := strconv.ParseFloat(text, 64)
		return f, nil
	case "date":
		t, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return nil, nil
		}
		return t, nil
	case "data":
		b, _ := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text), ""))
		return b, nil
	}
	return nil, nil
}

func charData(dec *xml.Decoder) (string, error) {
	var sb strings.Builder
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.CharData:
			if depth == 0 {
				sb.Write(t)
			}
		case xml.StartElement:
			depth++
		case xml.EndElement:
			if depth == 0 {
				return sb.String(), nil
			}
			depth--
		}
	}
}
