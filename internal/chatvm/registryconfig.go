package chatvm

import "strings"

// The registry cache for what runs in the chats' containers (k3s and k3d, kind, BuildKit):
// ready-made settings in /sb/docker/registry, which the chats read (the docker command, k3d
// and buildx read files where they run, in the chat; kind's nodes get the file with docker
// exec). Nothing is wrapped: an agent passes them on, as the README there says.

// buildkitRegistries are the registries buildkitd.toml sends through the cache: BuildKit takes
// mirrors per registry (no wildcard), so these are the common ones; another is pulled directly.
var buildkitRegistries = []string{"docker.io", "ghcr.io", "gcr.io", "quay.io", "registry.k8s.io", "public.ecr.aws",
	"mcr.microsoft.com", "registry.gitlab.com"}

// registryConfigs are /sb/docker/registry's files, by name.
func registryConfigs() map[string]string {
	var bk strings.Builder
	// A mirror is the cache's address alone: BuildKit asks a mirror for
	// /v2/<name>/…?ns=<registry> by itself (measured, BuildKit v0.35), and puts a mirror's own
	// path after /v2 (/v2/ns/docker.io/<name>: a repository the registry hasn't got).
	bk.WriteString(`# Switchboard's registry cache, for BuildKit:
#   docker buildx create --use --config /sb/docker/registry/buildkitd.toml \
#     --driver-opt env.http_proxy=http://198.18.0.1:3128 --driver-opt env.https_proxy=http://198.18.0.1:3128 \
#     --driver-opt env.no_proxy=198.18.0.1
# BuildKit takes mirrors per registry (it says which registry it asks for), so each is named
# here; another registry is pulled through the proxy.
`)
	for _, r := range buildkitRegistries {
		bk.WriteString("\n[registry.\"" + r + "\"]\n  mirrors = [\"" + ContainerMirrorAddr + "\"]\n")
	}
	bk.WriteString("\n[registry.\"" + ContainerMirrorAddr + "\"]\n  http = true\n")
	return map[string]string{
		"registries.yaml": `# Switchboard's registry cache, for k3s and k3d: every registry is tried there first, then
# the registry itself.
#   k3d cluster create --registry-config /sb/docker/registry/registries.yaml
mirrors:
  "*":
    endpoint:
      - "` + ContainerMirrorURL + `"
`,
		"hosts.toml": `# Switchboard's registry cache, for containerd (kind's nodes, as
# /etc/containerd/certs.d/_default/hosts.toml): every registry is tried there first, then the
# registry itself.
[host."` + ContainerMirrorURL + `"]
  capabilities = ["pull", "resolve"]
`,
		"buildkitd.toml": bk.String(),
		"README.md":      registryReadme,
	}
}

const registryReadme = `# The registry cache, for what runs in your containers

This machine keeps the images its chats pull (by digest; tags are always asked of the
registry). ` + "`docker pull`" + ` and ` + "`docker build`" + ` use it already. Runtimes inside your
containers use it when told: it is at ` + "`$SB_REGISTRY_MIRROR`" + ` (` + ContainerMirrorURL + `),
an address inside your Docker's VM: every container reaches it, your own shell doesn't. A
registry your network policy refuses isn't fetched through it either. Private images (those
that need a login) are kept only for the registries your project has a registry login for:
the user adds those in Project settings, and the cache uses them without you seeing them.
Others come from the registry itself.

Your shell's proxy (HTTP_PROXY, 127.0.0.1:3128) is this chat's own; inside your Docker the
proxy is http://198.18.0.1:3128. The docker command sets that one in the containers it
starts, but k3d's nodes and buildx's builder get none, and kind copies your shell's (which
doesn't work there): give them the right one, as below. What the cache serves needs no
proxy; anything else (a private image without the project's login, a registry it doesn't
serve, a node's own requests) does.

k3d (k3s; --api-port 127.0.0.1:… because k3d's kubeconfig otherwise says 0.0.0.0, which
kubectl sends to the proxy):

    k3d cluster create dev --api-port 127.0.0.1:6550 \
      --registry-config /sb/docker/registry/registries.yaml \
      -e HTTPS_PROXY=http://198.18.0.1:3128@server:0 -e HTTP_PROXY=http://198.18.0.1:3128@server:0 \
      -e NO_PROXY=198.18.0.1,localhost,127.0.0.1,10.42.0.0/16,10.43.0.0/16,.svc,.cluster.local@server:0

kind (containerd in each node reads hosts.toml; kind passes the proxy variables to its nodes):

    HTTP_PROXY=http://198.18.0.1:3128 HTTPS_PROXY=http://198.18.0.1:3128 NO_PROXY=198.18.0.1 \
    http_proxy= https_proxy= no_proxy= kind create cluster --config=- <<'KIND'
    kind: Cluster
    apiVersion: kind.x-k8s.io/v1alpha4
    containerdConfigPatches:
    - |-
      [plugins."io.containerd.grpc.v1.cri".registry]
        config_path = "/etc/containerd/certs.d"
    KIND
    for n in $(kind get nodes); do
      docker exec "$n" mkdir -p /etc/containerd/certs.d/_default
      docker exec -i "$n" cp /dev/stdin /etc/containerd/certs.d/_default/hosts.toml < /sb/docker/registry/hosts.toml
    done

BuildKit in a container of its own (buildx's docker-container driver; the default builder
needs nothing):

    docker buildx create --use --config /sb/docker/registry/buildkitd.toml \
      --driver-opt env.http_proxy=http://198.18.0.1:3128 \
      --driver-opt env.https_proxy=http://198.18.0.1:3128 --driver-opt env.no_proxy=198.18.0.1

buildkitd.toml names the common registries; for another, add a block with the same mirror
(the cache's address alone, no path: BuildKit says which registry it asks for):

    [registry."registry.example.com"]
      mirrors = ["198.18.0.1:31998"]

Anything else that speaks the registry API, from a container:
` + "`http://198.18.0.1:31998/v2/<name>/manifests/<ref>?ns=<registry>`" + `, or
` + "`http://198.18.0.1:31998/ns/<registry>/v2/...`" + ` where a query can't be added. The registry's
name is required; without it the answer is 404. Keep 198.18.0.1 in NO_PROXY.
`
