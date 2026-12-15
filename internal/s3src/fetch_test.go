package s3src

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Downloads must not run ahead of a slow consumer: at most workers
// objects are held, read or being read, but not yet handled.
func TestFetchHoldsAtMostWorkers(t *testing.T) {
	var mu sync.Mutex
	held, most := 0, 0
	old := get
	get = func(ctx context.Context, o Object) ([]byte, error) {
		mu.Lock()
		held++
		most = max(most, held)
		mu.Unlock()
		return []byte(o.Key), nil
	}
	defer func() { get = old }()

	var objs []Object
	for i := 0; i < 40; i++ {
		objs = append(objs, Object{Bucket: "logs", Key: fmt.Sprint(i)})
	}
	var order []string
	err := Fetch(context.Background(), objs, 4, func(o Object, b []byte) error {
		time.Sleep(2 * time.Millisecond) // a slow consumer
		order = append(order, string(b))
		mu.Lock()
		held--
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if most > 4 {
		t.Errorf("held %d objects at once, want at most 4", most)
	}
	for i, k := range order {
		if k != fmt.Sprint(i) {
			t.Fatalf("object %d handed out as %s: order lost", i, k)
		}
	}
}

func TestFetchStopsOnError(t *testing.T) {
	old := get
	get = func(ctx context.Context, o Object) ([]byte, error) { return nil, nil }
	defer func() { get = old }()
	var objs []Object
	for i := 0; i < 40; i++ {
		objs = append(objs, Object{Bucket: "logs", Key: fmt.Sprint(i)})
	}
	n := 0
	done := make(chan error)
	go func() {
		done <- Fetch(context.Background(), objs, 4, func(Object, []byte) error {
			if n++; n == 3 {
				return fmt.Errorf("stop")
			}
			return nil
		})
	}()
	select {
	case err := <-done:
		if err == nil || n != 3 {
			t.Errorf("err %v after %d objects", err, n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Fetch hung after an error")
	}
}
