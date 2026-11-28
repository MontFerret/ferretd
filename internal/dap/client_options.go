package dap

import "errors"

type (
	initializeClientOptions struct {
		SupportsVariableType   bool    `json:"supportsVariableType"`
		SupportsVariablePaging bool    `json:"supportsVariablePaging"`
		PathFormat             *string `json:"pathFormat"`
		LinesStartAt1          *bool   `json:"linesStartAt1"`
		ColumnsStartAt1        *bool   `json:"columnsStartAt1"`
	}

	clientOptions struct {
		variableType    bool
		variablePaging  bool
		pathFormat      pathFormat
		linesStartAt1   bool
		columnsStartAt1 bool
	}

	pathFormat string
)

const (
	pathFormatPath pathFormat = "path"
	pathFormatURI  pathFormat = "uri"
)

func (o initializeClientOptions) normalized() (clientOptions, error) {
	format := pathFormatPath

	if o.PathFormat != nil && *o.PathFormat != "" {
		format = pathFormat(*o.PathFormat)
	}

	if format != pathFormatPath && format != pathFormatURI {
		return clientOptions{}, errors.New("pathFormat must be path or uri")
	}

	linesStartAt1 := true

	if o.LinesStartAt1 != nil {
		linesStartAt1 = *o.LinesStartAt1
	}

	columnsStartAt1 := true

	if o.ColumnsStartAt1 != nil {
		columnsStartAt1 = *o.ColumnsStartAt1
	}

	return clientOptions{
		variableType:    o.SupportsVariableType,
		variablePaging:  o.SupportsVariablePaging,
		pathFormat:      format,
		linesStartAt1:   linesStartAt1,
		columnsStartAt1: columnsStartAt1,
	}, nil
}
