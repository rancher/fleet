package trigger

import (
	"net/http"
	"slices"
	"testing"
	"testing/synctest"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestWatcherResourceVersionOnReconnect(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status *metav1.Status
		want   string
	}{
		{
			name:   "expired",
			status: &metav1.Status{Reason: metav1.StatusReasonExpired, Code: http.StatusGone},
			want:   "",
		},
		{
			name:   "gone",
			status: &metav1.Status{Reason: metav1.StatusReasonGone, Code: http.StatusGone},
			want:   "",
		},
		{
			name:   "transient error",
			status: &metav1.Status{Reason: metav1.StatusReasonServiceUnavailable, Code: http.StatusServiceUnavailable},
			want:   "42",
		},
		{
			name: "normal close",
			want: "42",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewSimpleDynamicClient(runtime.NewScheme())
				w := &watcher{client: client, gvr: schema.GroupVersionResource{Version: "v1", Resource: "services"}}
				var versions []string
				client.PrependWatchReactor("services", func(action k8stesting.Action) (bool, watch.Interface, error) {
					opts := action.(k8stesting.WatchAction).GetWatchRestrictions()
					versions = append(versions, opts.ResourceVersion)
					stream := watch.NewRaceFreeFake()
					switch len(versions) {
					case 1:
						bookmark := &metav1.PartialObjectMetadata{}
						bookmark.SetResourceVersion("42")
						stream.Action(watch.Bookmark, bookmark)
					case 2:
						if tt.status != nil {
							stream.Error(tt.status)
						}
					default:
						w.Stop()
					}
					stream.Stop()
					return true, stream, nil
				})

				w.Start(t.Context())

				if want := []string{"", "42", tt.want}; !slices.Equal(versions, want) {
					t.Errorf("watch resource versions = %q, want %q", versions, want)
				}
			})
		})
	}
}
