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
	bk.WriteString(`# Switchboard's registry cache, for BuildKit:
#   docker buildx create --use --config /sb/docker/registry/buildkitd.toml
# BuildKit takes mirrors per registry, so each is named here (the cache needs the registry's
# name: /ns/<registry>); another registry is pulled directly.
`)
	for _, r := range buildkitRegistries {
		bk.WriteString("\n[registry.\"" + r + "\"]\n  mirrors = [\"" + ContainerMirrorAddr + "/ns/" + r + "\"]\n")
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
reachable from every container of your Docker. A registry your network policy refuses isn't
fetched through it either. Private images (those that need a login) aren't kept.

k3d (k3s):

    k3d cluster create dev --registry-config /sb/docker/registry/registries.yaml

kind (containerd in each node; once the cluster is up):

    kind create cluster --config=- <<'KIND'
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

BuildKit in a container of its own (buildx's docker-container driver):

    docker buildx create --use --config /sb/docker/registry/buildkitd.toml

Anything else that speaks the registry API: ` + "`http://198.18.0.1:31998/v2/<name>/manifests/<ref>?ns=<registry>`" + `,
or ` + "`http://198.18.0.1:31998/ns/<registry>/v2/...`" + ` where a query can't be added. The registry's
name is required; without it the answer is 404. Keep 198.18.0.1 in NO_PROXY (the docker
command sets it in the containers it starts).

The cache is reached with or without proxy settings. What it doesn't have (a private image)
comes from the registry itself, through the proxy: the docker command sets HTTP_PROXY and the
rest in the containers it starts, but k3d's nodes and buildx's builder may not get them. Look
with ` + "`docker exec <node> env | grep -i _proxy`" + `; when missing, pass them:
` + "`k3d cluster create ... -e HTTPS_PROXY=http://198.18.0.1:3128 -e NO_PROXY=198.18.0.1,localhost,127.0.0.1,...`" + `,
` + "`docker buildx create ... --driver-opt env.https_proxy=http://198.18.0.1:3128 --driver-opt env.no_proxy=198.18.0.1`" + `.
`
