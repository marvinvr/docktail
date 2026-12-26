package docker

import (
	"slices"
	"strconv"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	apptypes "github.com/marvinvr/docktail/types"
)

func TestParseTags(t *testing.T) {
	defaultTags := []string{"tag:container"}

	tests := []struct {
		name    string
		tagsStr string
		want    []string
	}{
		{
			name:    "splits and trims comma-separated tags",
			tagsStr: " tag:web , tag:production ",
			want:    []string{"tag:web", "tag:production"},
		},
		{
			name:    "drops duplicates keeping first occurrence order",
			tagsStr: "tag:web,tag:production,tag:web",
			want:    []string{"tag:web", "tag:production"},
		},
		{
			name:    "skips empty entries",
			tagsStr: "tag:web,,tag:production,",
			want:    []string{"tag:web", "tag:production"},
		},
		{
			name:    "empty label falls back to default tags",
			tagsStr: "",
			want:    []string{"tag:container"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseTags(tt.tagsStr, "test-container", defaultTags)
			if !slices.Equal(got, tt.want) {
				t.Errorf("parseTags(%q) = %v, want %v", tt.tagsStr, got, tt.want)
			}
		})
	}

	t.Run("fallback returns a copy of the defaults", func(t *testing.T) {
		got := parseTags("", "test-container", defaultTags)
		got[0] = "tag:mutated"
		if defaultTags[0] != "tag:container" {
			t.Errorf("mutating the result changed defaultTags to %v", defaultTags)
		}
	})
}

func TestResolveProtocols(t *testing.T) {
	tests := []struct {
		name                    string
		containerID             string
		targetPort              string
		servicePort             string
		serviceProtocol         string
		protocol                string
		expectedProtocol        string
		expectedServicePort     string
		expectedServiceProtocol string
		expectError             bool
	}{
		{
			name:                    "all empty defaults to http/80/http",
			containerID:             "abcdef123456",
			targetPort:              "8080",
			servicePort:             "",
			serviceProtocol:         "",
			protocol:                "",
			expectedProtocol:        "http",
			expectedServicePort:     "80",
			expectedServiceProtocol: "http",
		},
		{
			name:                    "container port 443 defaults protocol to https",
			containerID:             "abcdef123456",
			targetPort:              "443",
			servicePort:             "",
			serviceProtocol:         "",
			protocol:                "",
			expectedProtocol:        "https",
			expectedServicePort:     "80",
			expectedServiceProtocol: "http",
		},
		{
			name:                    "tcp backend defaults service to tcp",
			containerID:             "abcdef123456",
			targetPort:              "5432",
			servicePort:             "",
			serviceProtocol:         "",
			protocol:                "tcp",
			expectedProtocol:        "tcp",
			expectedServicePort:     "80",
			expectedServiceProtocol: "tcp",
		},
		{
			name:                    "tls-terminated-tcp backend defaults service to same",
			containerID:             "abcdef123456",
			targetPort:              "5432",
			servicePort:             "",
			serviceProtocol:         "",
			protocol:                "tls-terminated-tcp",
			expectedProtocol:        "tls-terminated-tcp",
			expectedServicePort:     "80",
			expectedServiceProtocol: "tls-terminated-tcp",
		},
		{
			name:                    "service-protocol set, port unset: https defaults to 443",
			containerID:             "abcdef123456",
			targetPort:              "8080",
			servicePort:             "",
			serviceProtocol:         "https",
			protocol:                "",
			expectedProtocol:        "http",
			expectedServicePort:     "443",
			expectedServiceProtocol: "https",
		},
		{
			name:                    "service-protocol set, port unset: http defaults to 80",
			containerID:             "abcdef123456",
			targetPort:              "8080",
			servicePort:             "",
			serviceProtocol:         "http",
			protocol:                "",
			expectedProtocol:        "http",
			expectedServicePort:     "80",
			expectedServiceProtocol: "http",
		},
		{
			name:                    "service-port set, protocol unset: 443 defaults to https",
			containerID:             "abcdef123456",
			targetPort:              "8080",
			servicePort:             "443",
			serviceProtocol:         "",
			protocol:                "",
			expectedProtocol:        "http",
			expectedServicePort:     "443",
			expectedServiceProtocol: "https",
		},
		{
			name:                    "service-port set, protocol unset: 80 defaults to http",
			containerID:             "abcdef123456",
			targetPort:              "8080",
			servicePort:             "80",
			serviceProtocol:         "",
			protocol:                "",
			expectedProtocol:        "http",
			expectedServicePort:     "80",
			expectedServiceProtocol: "http",
		},
		{
			name:                    "service-port set to non-standard, protocol unset: defaults to http",
			containerID:             "abcdef123456",
			targetPort:              "8080",
			servicePort:             "3000",
			serviceProtocol:         "",
			protocol:                "",
			expectedProtocol:        "http",
			expectedServicePort:     "3000",
			expectedServiceProtocol: "http",
		},
		{
			name:                    "service-port with tcp backend defaults to tcp protocol",
			containerID:             "abcdef123456",
			targetPort:              "5432",
			servicePort:             "5432",
			serviceProtocol:         "",
			protocol:                "tcp",
			expectedProtocol:        "tcp",
			expectedServicePort:     "5432",
			expectedServiceProtocol: "tcp",
		},
		{
			name:                    "both explicitly set",
			containerID:             "abcdef123456",
			targetPort:              "8080",
			servicePort:             "443",
			serviceProtocol:         "https",
			protocol:                "http",
			expectedProtocol:        "http",
			expectedServicePort:     "443",
			expectedServiceProtocol: "https",
		},
		{
			name:        "invalid target protocol",
			containerID: "abcdef123456",
			targetPort:  "8080",
			protocol:    "invalid",
			expectError: true,
		},
		{
			name:            "invalid service protocol",
			containerID:     "abcdef123456",
			targetPort:      "8080",
			servicePort:     "443",
			serviceProtocol: "invalid",
			protocol:        "http",
			expectError:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			protocol, servicePort, serviceProtocol, err := resolveProtocols(
				tt.containerID, tt.targetPort, tt.servicePort, tt.serviceProtocol, tt.protocol,
			)

			if tt.expectError {
				if err == nil {
					t.Fatal("expected error but got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if protocol != tt.expectedProtocol {
				t.Errorf("protocol = %q, want %q", protocol, tt.expectedProtocol)
			}
			if servicePort != tt.expectedServicePort {
				t.Errorf("servicePort = %q, want %q", servicePort, tt.expectedServicePort)
			}
			if serviceProtocol != tt.expectedServiceProtocol {
				t.Errorf("serviceProtocol = %q, want %q", serviceProtocol, tt.expectedServiceProtocol)
			}
		})
	}
}

func TestParseProxyProtocol(t *testing.T) {
	tests := []struct {
		name            string
		value           string
		serviceProtocol string
		want            int
		wantError       bool
	}{
		{
			name:            "unset on tcp",
			value:           "",
			serviceProtocol: "tcp",
			want:            0,
		},
		{
			name:            "unset on https",
			value:           "",
			serviceProtocol: "https",
			want:            0,
		},
		{
			name:            "version 1 on tcp",
			value:           "1",
			serviceProtocol: "tcp",
			want:            1,
		},
		{
			name:            "version 2 on tcp",
			value:           "2",
			serviceProtocol: "tcp",
			want:            2,
		},
		{
			name:            "version 2 on tls-terminated-tcp",
			value:           "2",
			serviceProtocol: "tls-terminated-tcp",
			want:            2,
		},
		{
			name:            "trims whitespace",
			value:           " 2 ",
			serviceProtocol: "tcp",
			want:            2,
		},
		{
			name:            "rejected on http",
			value:           "2",
			serviceProtocol: "http",
			wantError:       true,
		},
		{
			name:            "rejected on https",
			value:           "1",
			serviceProtocol: "https",
			wantError:       true,
		},
		{
			name:            "invalid version",
			value:           "3",
			serviceProtocol: "tcp",
			wantError:       true,
		},
		{
			name:            "non-numeric",
			value:           "true",
			serviceProtocol: "tcp",
			wantError:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseProxyProtocol(tt.value, tt.serviceProtocol)
			if tt.wantError {
				if err == nil {
					t.Fatal("expected error but got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("parseProxyProtocol(%q, %q) = %d, want %d", tt.value, tt.serviceProtocol, got, tt.want)
			}
		})
	}
}

func TestParseAcceptAppCaps(t *testing.T) {
	tests := []struct {
		name            string
		value           string
		serviceProtocol string
		want            []string
		wantError       bool
	}{
		{name: "unset", serviceProtocol: "http"},
		{name: "blank on tcp", value: " ", serviceProtocol: "tcp"},
		{name: "single", value: "example.com/cap/myapp", serviceProtocol: "http", want: []string{"example.com/cap/myapp"}},
		{name: "sorted, trimmed, without duplicates", value: "example.com/cap/b, example.com/cap/a,example.com/cap/b", serviceProtocol: "https", want: []string{"example.com/cap/a", "example.com/cap/b"}},
		{name: "rejects tcp", value: "example.com/cap/myapp", serviceProtocol: "tcp", wantError: true},
		{name: "rejects tls-terminated-tcp", value: "example.com/cap/myapp", serviceProtocol: "tls-terminated-tcp", wantError: true},
		{name: "rejects name without domain", value: "cap/myapp", serviceProtocol: "http", wantError: true},
		{name: "rejects domain without name", value: "example.com", serviceProtocol: "http", wantError: true},
		{name: "rejects URL", value: "https://example.com/cap/myapp", serviceProtocol: "http", wantError: true},
		{name: "rejects empty element", value: "example.com/cap/a,,example.com/cap/b", serviceProtocol: "http", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseAcceptAppCaps(tt.value, tt.serviceProtocol)
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v, want error %v", err, tt.wantError)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("parseAcceptAppCaps(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestParseServicePath(t *testing.T) {
	tests := []struct {
		name            string
		value           string
		declared        bool
		serviceProtocol string
		want            string
		wantError       bool
	}{
		{name: "unset HTTP defaults to root", serviceProtocol: "http", want: "/"},
		{name: "custom HTTPS path", value: "/api", declared: true, serviceProtocol: "https", want: "/api"},
		{name: "trims whitespace", value: " /api/v1 ", declared: true, serviceProtocol: "http", want: "/api/v1"},
		{name: "TCP has no path", serviceProtocol: "tcp", want: ""},
		{name: "rejects path without slash", value: "api", declared: true, serviceProtocol: "http", wantError: true},
		{name: "rejects path on TCP", value: "/api", declared: true, serviceProtocol: "tcp", wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseServicePath(tt.value, tt.declared, tt.serviceProtocol)
			if tt.wantError {
				if err == nil {
					t.Fatal("expected error but got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("parseServicePath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseHTTPRedirect(t *testing.T) {
	tests := []struct {
		name            string
		value           string
		serviceProtocol string
		servicePort     string
		want            bool
		wantError       bool
	}{
		{name: "unset is on for https", serviceProtocol: "https", servicePort: "443", want: true},
		{name: "unset is on for custom https port", serviceProtocol: "https", servicePort: "8443", want: true},
		{name: "unset is off for https on port 80", serviceProtocol: "https", servicePort: "80"},
		{name: "unset on http is off", serviceProtocol: "http", servicePort: "80"},
		{name: "unset on tcp is off", serviceProtocol: "tcp", servicePort: "443"},
		{name: "false opts out on https", value: "false", serviceProtocol: "https", servicePort: "443"},
		{name: "blank opts nothing out", value: "  ", serviceProtocol: "https", servicePort: "443", want: true},
		{name: "true on https", value: "true", serviceProtocol: "https", servicePort: "443", want: true},
		{name: "true on custom https port", value: " TRUE ", serviceProtocol: "https", servicePort: "8443", want: true},
		{name: "false on http is accepted", value: "false", serviceProtocol: "http", servicePort: "80"},
		{name: "rejects garbage", value: "yes please", serviceProtocol: "https", servicePort: "443", wantError: true},
		{name: "rejects http", value: "true", serviceProtocol: "http", servicePort: "8080", wantError: true},
		{name: "rejects tcp", value: "true", serviceProtocol: "tcp", servicePort: "443", wantError: true},
		{name: "rejects https on port 80", value: "true", serviceProtocol: "https", servicePort: "80", wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseHTTPRedirect(tt.value, tt.serviceProtocol, tt.servicePort)
			if tt.wantError {
				if err == nil {
					t.Fatal("expected error but got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("parseHTTPRedirect() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestResolveDescription(t *testing.T) {
	tests := []struct {
		name         string
		labels       map[string]string
		image        string
		wantDeclared string
		wantFallback string
	}{
		{name: "label wins", labels: map[string]string{apptypes.LabelDescription: "Media"}, image: "nginx:1.27", wantDeclared: "Media"},
		{name: "empty label opts out", labels: map[string]string{apptypes.LabelDescription: ""}, image: "nginx:1.27"},
		{name: "OCI title and version", labels: map[string]string{ocispec.AnnotationTitle: "Jellyfin", ocispec.AnnotationVersion: "10.10.3"}, image: "jellyfin/jellyfin:latest", wantFallback: "Jellyfin:10.10.3"},
		{name: "OCI title only", labels: map[string]string{ocispec.AnnotationTitle: "Jellyfin"}, image: "jellyfin/jellyfin:latest", wantFallback: "Jellyfin"},
		{name: "image tag without digest", image: "nginx:1.27@sha256:abc", wantFallback: "nginx:1.27"},
		{name: "bare image ID is blank", image: "sha256:abc"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			declared, fallback := resolveDescription(tt.labels, apptypes.LabelDescription, tt.image)
			if declared != tt.wantDeclared || fallback != tt.wantFallback {
				t.Errorf("resolveDescription() = (%q, %q), want (%q, %q)", declared, fallback, tt.wantDeclared, tt.wantFallback)
			}
		})
	}
}

func TestManagedContainerDetection(t *testing.T) {
	tests := []struct {
		name        string
		labels      map[string]string
		wantService bool
		wantFunnel  bool
		wantManaged bool
	}{
		{
			name:        "service only container",
			labels:      map[string]string{apptypes.LabelEnable: "true"},
			wantService: true,
			wantManaged: true,
		},
		{
			name:        "funnel only container",
			labels:      map[string]string{apptypes.LabelFunnelEnable: "true"},
			wantFunnel:  true,
			wantManaged: true,
		},
		{
			name:        "service and funnel container",
			labels:      map[string]string{apptypes.LabelEnable: "true", apptypes.LabelFunnelEnable: "true"},
			wantService: true,
			wantFunnel:  true,
			wantManaged: true,
		},
		{
			name:        "unmanaged container",
			labels:      map[string]string{},
			wantManaged: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isServiceEnabled(tt.labels); got != tt.wantService {
				t.Errorf("isServiceEnabled() = %v, want %v", got, tt.wantService)
			}
			if got := isFunnelEnabled(tt.labels); got != tt.wantFunnel {
				t.Errorf("isFunnelEnabled() = %v, want %v", got, tt.wantFunnel)
			}
			if got := isManagedContainer(tt.labels); got != tt.wantManaged {
				t.Errorf("isManagedContainer() = %v, want %v", got, tt.wantManaged)
			}
		})
	}
}

func TestParseFunnelPath(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		want      string
		wantError bool
	}{
		{
			name:  "empty path defaults to root",
			input: "",
			want:  "/",
		},
		{
			name:  "root path",
			input: "/",
			want:  "/",
		},
		{
			name:  "nested path",
			input: "/webhook/github",
			want:  "/webhook/github",
		},
		{
			name:  "trims whitespace",
			input: " /foobar ",
			want:  "/foobar",
		},
		{
			name:      "missing leading slash",
			input:     "foobar",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFunnelPath(tt.input)
			if tt.wantError {
				if err == nil {
					t.Fatal("expected error but got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("parseFunnelPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIndexedPortRegex(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		shouldMatch   bool
		expectedIndex string
	}{
		{"standard indexed port", "docktail.service.1.port", true, "1"},
		{"higher index", "docktail.service.42.port", true, "42"},
		{"zero index", "docktail.service.0.port", true, "0"},
		{"primary port label", "docktail.service.port", false, ""},
		{"indexed service-port", "docktail.service.1.service-port", false, ""},
		{"indexed protocol", "docktail.service.1.protocol", false, ""},
		{"non-numeric index", "docktail.service.abc.port", false, ""},
		{"empty index", "docktail.service..port", false, ""},
		{"enable label", "docktail.service.enable", false, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matches := indexedPortRegex.FindStringSubmatch(tt.input)
			if tt.shouldMatch {
				if matches == nil {
					t.Fatal("expected match but got nil")
				}
				if matches[1] != tt.expectedIndex {
					t.Errorf("captured index = %q, want %q", matches[1], tt.expectedIndex)
				}
			} else {
				if matches != nil {
					t.Errorf("expected no match but got %v", matches)
				}
			}
		})
	}
}

func TestDuplicateServicePortDetection(t *testing.T) {
	// Exercises the dedup logic used in parseIndexedPorts: duplicates are
	// scoped by service name + port, so different services can use the same port.
	tests := []struct {
		name               string
		primaryServiceName string
		primaryServicePort string
		indexedPorts       []struct {
			index       int
			serviceName string
			servicePort string
		}
		expectedAccepted []int // indices that should pass dedup
		expectedSkipped  []int // indices that should be skipped
	}{
		{
			name:               "no duplicates, different names",
			primaryServiceName: "primary",
			primaryServicePort: "443",
			indexedPorts: []struct {
				index       int
				serviceName string
				servicePort string
			}{
				{1, "svc-a", "8080"},
				{2, "svc-b", "3000"},
			},
			expectedAccepted: []int{1, 2},
		},
		{
			name:               "same name and port as primary is skipped",
			primaryServiceName: "myapp",
			primaryServicePort: "80",
			indexedPorts: []struct {
				index       int
				serviceName string
				servicePort string
			}{
				{1, "myapp", "80"},
				{2, "other", "3000"},
			},
			expectedAccepted: []int{2},
			expectedSkipped:  []int{1},
		},
		{
			name:               "same port different names is allowed",
			primaryServiceName: "primary",
			primaryServicePort: "443",
			indexedPorts: []struct {
				index       int
				serviceName string
				servicePort string
			}{
				{1, "svc-a", "443"},
				{2, "svc-b", "443"},
			},
			expectedAccepted: []int{1, 2},
		},
		{
			name:               "same name same port across indices is skipped",
			primaryServiceName: "primary",
			primaryServicePort: "443",
			indexedPorts: []struct {
				index       int
				serviceName string
				servicePort string
			}{
				{1, "svc-a", "8080"},
				{2, "svc-a", "8080"},
			},
			expectedAccepted: []int{1},
			expectedSkipped:  []int{2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usedServicePorts := map[string]int{
				tt.primaryServiceName + ":" + tt.primaryServicePort: 0,
			}
			var accepted, skipped []int

			for _, ip := range tt.indexedPorts {
				dedupKey := ip.serviceName + ":" + ip.servicePort
				if _, exists := usedServicePorts[dedupKey]; exists {
					skipped = append(skipped, ip.index)
					continue
				}
				usedServicePorts[dedupKey] = ip.index
				accepted = append(accepted, ip.index)
			}

			if len(accepted) != len(tt.expectedAccepted) {
				t.Errorf("accepted = %v, want %v", accepted, tt.expectedAccepted)
			}
			for i, idx := range accepted {
				if i < len(tt.expectedAccepted) && idx != tt.expectedAccepted[i] {
					t.Errorf("accepted[%d] = %d, want %d", i, idx, tt.expectedAccepted[i])
				}
			}

			if len(skipped) != len(tt.expectedSkipped) {
				t.Errorf("skipped = %v, want %v", skipped, tt.expectedSkipped)
			}
			for i, idx := range skipped {
				if i < len(tt.expectedSkipped) && idx != tt.expectedSkipped[i] {
					t.Errorf("skipped[%d] = %d, want %d", i, idx, tt.expectedSkipped[i])
				}
			}
		})
	}
}

func TestCollectIndexedPorts(t *testing.T) {
	// Test that we correctly extract indices from label maps
	tests := []struct {
		name            string
		labels          map[string]string
		expectedIndices []int
	}{
		{
			name:            "no indexed labels",
			labels:          map[string]string{"docktail.service.port": "8080"},
			expectedIndices: nil,
		},
		{
			name: "single indexed port",
			labels: map[string]string{
				"docktail.service.1.port": "3000",
			},
			expectedIndices: []int{1},
		},
		{
			name: "multiple indexed ports",
			labels: map[string]string{
				"docktail.service.1.port": "3000",
				"docktail.service.2.port": "5432",
			},
			expectedIndices: []int{1, 2},
		},
		{
			name: "non-contiguous indices",
			labels: map[string]string{
				"docktail.service.1.port": "3000",
				"docktail.service.5.port": "5432",
				"docktail.service.3.port": "6379",
			},
			expectedIndices: []int{1, 3, 5},
		},
		{
			name: "only related labels are counted",
			labels: map[string]string{
				"docktail.service.1.port":             "3000",
				"docktail.service.1.service-port":     "3000",
				"docktail.service.1.protocol":         "tcp",
				"docktail.service.1.service-protocol": "tcp",
			},
			expectedIndices: []int{1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			indices := map[int]bool{}
			for key := range tt.labels {
				if matches := indexedPortRegex.FindStringSubmatch(key); matches != nil {
					idx, err := strconv.Atoi(matches[1])
					if err != nil {
						continue
					}
					indices[idx] = true
				}
			}

			if tt.expectedIndices == nil {
				if len(indices) != 0 {
					t.Errorf("expected no indices, got %v", indices)
				}
				return
			}

			if len(indices) != len(tt.expectedIndices) {
				t.Errorf("expected %d indices, got %d", len(tt.expectedIndices), len(indices))
			}

			for _, expected := range tt.expectedIndices {
				if !indices[expected] {
					t.Errorf("expected index %d to be present", expected)
				}
			}
		})
	}
}
