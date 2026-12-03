package apienv

import "os"

func IAMEndpoint() string {
	if v := os.Getenv("NSC_IAM_ENDPOINT"); v != "" {
		return v
	}

	return GlobalEndpoint()
}

func GlobalEndpoint() string {
	if v := os.Getenv("NSC_GLOBAL_ENDPOINT"); v != "" {
		return v
	}

	return "https://private-api.global.namespaceapis.com"
}

// PublicGlobalEndpoint returns the endpoint of Namespace's public global API
// (e.g. runner profiles, egress policies).
func PublicGlobalEndpoint() string {
	if v := os.Getenv("NSC_PUBLIC_GLOBAL_ENDPOINT"); v != "" {
		return v
	}

	return "https://global.namespaceapis.com"
}
