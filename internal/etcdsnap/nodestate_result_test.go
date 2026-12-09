package etcdsnap

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ctrliq/stratum/internal/objstore"
)

func TestNodeStateResultNamesAStopApartFromAFailure(t *testing.T) {
	target := &objstore.Target{Bucket: "b", Prefix: "p"}
	cut := fmt.Errorf("objstore: upload x: %w", context.Canceled)
	for _, tc := range []struct {
		name string
		in   nodeStateResult
		want NodeStateResult
	}{
		{"lock wait stopped", nodeStateResult{save: context.Canceled},
			NodeStateResult{Result: NodeStateStopped}},
		{"upload stopped", nodeStateResult{path: "/d/x", uploaded: true, upload: cut},
			NodeStateResult{Path: "/d/x", Result: NodeStateStopped, Upload: &UploadResult{Bucket: "b", Prefix: "p", Key: "p/x", Condition: "cancelled"}}},
		{"save failed", nodeStateResult{save: errors.New("boom")},
			NodeStateResult{Result: NodeStateFailed, Condition: NodeStateSaveFailed}},
		{"saved, no target", nodeStateResult{path: "/d/x"},
			NodeStateResult{Path: "/d/x", Result: NodeStateSaved}},
	} {
		got := tc.in.result(target, "x")
		if got.Path != tc.want.Path || got.Result != tc.want.Result || got.Condition != tc.want.Condition ||
			(got.Upload == nil) != (tc.want.Upload == nil) || (got.Upload != nil && *got.Upload != *tc.want.Upload) {
			t.Errorf("%s: result = %+v (upload %+v), want %+v (upload %+v)", tc.name, got, got.Upload, tc.want, tc.want.Upload)
		}
	}
}
