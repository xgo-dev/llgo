package syntax_test

var initOrder []string

func init() {
	initOrder = append(initOrder, "a1")
}

func init() {
	initOrder = append(initOrder, "a2")
}
