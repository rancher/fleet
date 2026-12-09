package names

import "testing"

func TestClusterNamespace(t *testing.T) {
	t.Parallel()
	tests := []struct {
		namespace string
		name      string
		want      string
	}{
		{
			// The local cluster of a standalone Fleet installation. The
			// expected value is taken from a running installation, so a
			// change to the naming scheme is caught here: it would move every
			// existing cluster to a new namespace.
			namespace: "fleet-local",
			name:      "local",
			want:      "cluster-fleet-local-local-1a3d67d0a899",
		},
		{
			// A cluster registered by an agent, also taken from a running
			// installation.
			namespace: "fleet-default",
			name:      "cluster-890b19e7d79e",
			want:      "cluster-fleet-default-cluster-890b19e7d79e-760771dbe1ac",
		},
	}
	for _, tt := range tests {
		t.Run(tt.namespace+"/"+tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ClusterNamespace(tt.namespace, tt.name); got != tt.want {
				t.Errorf("ClusterNamespace(%q, %q) = %q, want %q", tt.namespace, tt.name, got, tt.want)
			}
		})
	}
}
