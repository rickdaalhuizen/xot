package tool

import (
	"fmt"
	"strings"
)

const dataClose = "</external_data"

// External text reaches the model inside a marked block: a closing tag in the text cannot end the block early.
func external(source string, status int, text string) string {
	text = strings.ReplaceAll(text, dataClose, `<\/external_data`)
	return fmt.Sprintf("<external_data source=%q status=\"%d\">\n%s\n</external_data>", source, status, text)
}

func refused(format string, a ...any) (string, error) {
	return "refused: " + fmt.Sprintf(format, a...), nil
}
