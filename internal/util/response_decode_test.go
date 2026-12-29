package util

import (
	"errors"
	"reflect"
	"testing"
)

func TestDecodeResponseBodyCompositeClose(t *testing.T) {
	wantErr := errors.New("first close error")
	var order []int
	body := &compositeReadCloser{closers: []func() error{
		func() error { order = append(order, 1); return wantErr },
		nil,
		func() error { order = append(order, 2); return errors.New("second close error") },
	}}
	if errClose := body.Close(); !errors.Is(errClose, wantErr) || !reflect.DeepEqual(order, []int{1, 2}) {
		t.Fatalf("close must attempt all closers and return first error: %v, order=%v", errClose, order)
	}
}
