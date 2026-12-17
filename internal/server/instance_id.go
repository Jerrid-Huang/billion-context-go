package server

import "strconv"

// indexFromInstanceID reads the message-array index out of an instance id
// suffix (base#index). The suffix is a position in the request, never a ref.
func indexFromInstanceID(suffix string) (int, bool) {
	index, err := strconv.Atoi(suffix)
	if err != nil || index < 0 {
		return 0, false
	}
	return index, true
}
