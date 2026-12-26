package openai

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestReadResponsesRequestConsumesItemsBeforeReadingSuffix(t *testing.T) {
	const prefix = `{"model":"test","input":[{"role":"user","content":"first"},`
	suffix := strings.NewReader(`{"role":"user","content":"last"}],"stream":true}`)
	reader := io.MultiReader(strings.NewReader(prefix), suffix)
	var contents []string
	request, err := ReadResponsesRequest(
		reader,
		func(item ResponsesInputMessage, _ json.RawMessage) error {
			if len(contents) == 0 && suffix.Len() == 0 {
				t.Fatal("decoder read the suffix before delivering the first item")
			}

			contents = append(contents, string(item.Content))

			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(contents) != 2 || contents[0] != `"first"` || contents[1] != `"last"` {
		t.Fatalf("messages = %v", contents)
	}

	if request.Stream == nil || !*request.Stream ||
		request.Fields.Presence("input") != ResponsesFieldPresent {
		t.Fatal("decoder lost input presence or stream setting")
	}
}
