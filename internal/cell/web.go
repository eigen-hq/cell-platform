package cell

// WebAccess is the ConfigMap in SystemNamespace that says whether the
// cell's agents may search and read the web (E-359): key "enabled", "true"
// or absent. It ships without data, so an update keeps what an admin set;
// the API writes it, the operator runs the search engine while it is on.
const WebAccess = "cell-web"

// Search is the name of the cell's own search engine (SearXNG): its
// Deployment, Service and settings in SystemNamespace (E-359).
const Search = "cell-search"

// WebOn says whether the data of ConfigMap WebAccess switches web access on.
func WebOn(data map[string]string) bool { return data["enabled"] == "true" }
