package configerr

type Field string

func (field Field) Error() string { return string(field) }
