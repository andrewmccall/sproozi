package boundedio

import "io"

// Watched remembers the error that reading From ended with, also its end, so that a
// copy that failed can tell what it read from what it wrote to.
type Watched struct {
	From io.Reader
	Err  error
}

func (w *Watched) Read(data []byte) (int, error) {
	n, err := w.From.Read(data)
	if err != nil {
		w.Err = err
	}
	return n, err
}
