package names

// ClusterNamespace returns the name of the namespace that holds a Cluster's
// BundleDeployments and its agent's service account, for a Cluster identified
// by its namespace and name, e.g.
// "cluster-fleet-local-cluster-294db1acfa77-d9ccf852678f".
//
// Controllers must use this function instead of reading
// Cluster.Status.Namespace. The agent of the Cluster is allowed to patch the
// Cluster's status, so the status field is not a trusted source for this name.
// Controllers write the computed value to the status, where it is kept for
// display only.
func ClusterNamespace(clusterNamespace, clusterName string) string {
	return SafeConcatName("cluster",
		clusterNamespace,
		clusterName,
		KeyHash(clusterNamespace+"::"+clusterName))
}
