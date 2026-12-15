#!/usr/bin/env bash
# Run inside the image chroot. Only manifest entries go to stdout.
set -euo pipefail
shopt -s inherit_errexit
export PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin
export TERM=dumb

case "$1" in
	x86_64) arch=x64 ;;
	aarch64|arm64) arch=arm64 ;;
	*) echo "unsupported tool architecture: $1" >&2; exit 1 ;;
esac
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

download() {
	curl -fsSL --connect-timeout 15 --max-time 300 --retry 3 "$1" -o "$work/download"
}

# Resolve the tag and checksum together so a new release during the build
# cannot change the asset or its companion npm package.
github_asset() {
	local repo=$1 asset=$2 tag sha
	download "https://api.github.com/repos/$repo/releases/latest"
	tag=$(jq -er 'select(.draft == false and .prerelease == false) |
		.tag_name | select(test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))' "$work/download")
	sha=$(jq -er --arg name "$asset" '.assets[] | select(.name == $name) |
		.digest | capture("^sha256:(?<hex>[a-f0-9]{64})$").hex' "$work/download")
	download "https://github.com/$repo/releases/download/$tag/$asset"
	printf '%s  %s\n' "$sha" "$work/download" | sha256sum -c - >&2
	printf '%s\n' "${tag#v}"
}

npm_package() {
	local pkg=$1 version=$2 target=$3 integrity
	shift 3
	download "https://registry.npmjs.org/$pkg/$version"
	integrity=$(jq -er --arg version "$version" 'select(.version == $version) | .dist.integrity' "$work/download")
	download "https://registry.npmjs.org/$pkg/-/${pkg##*/}-$version.tgz"
	if [[ $integrity != "sha512-$(openssl dgst -sha512 -binary "$work/download" | base64 -w0)" ]]; then
		echo "integrity mismatch for $pkg@$version" >&2
		exit 1
	fi
	install -d "$target"
	tar -xzf "$work/download" --no-same-owner -C "$target" --strip-components=1 "$@"
}

install -d /opt /usr/local/bin
agent_version=$(github_asset vercel-labs/agent-browser "agent-browser-linux-$arch")
install -D -m 0755 "$work/download" /opt/agent-browser/bin/agent-browser
ln -sfn /opt/agent-browser/bin/agent-browser /usr/local/bin/agent-browser
npm_package agent-browser "$agent_version" /opt/agent-browser package/skills package/skill-data
agent-browser --version >&2
agent-browser skills get core --full >/dev/null
chromium --version >&2
echo "agent_browser_version=$agent_version"

case "$2" in
	arch)
		pi_version=$(github_asset earendil-works/pi "pi-linux-$arch.tar.gz")
		tar -xzf "$work/download" --no-same-owner -C /opt
		printf 'v%s' "$pi_version" >/opt/pi/VERSION
		ln -sfn /opt/pi/pi /usr/local/bin/pi
		pi --version >&2
		echo "pi_version=$pi_version"
		;;
	debian)
		# Debian Node searches /usr/share/nodejs after project-local dependencies.
		download https://registry.npmjs.org/@playwright/test/latest
		version=$(jq -er '.version | select(test("^[0-9]+\\.[0-9]+\\.[0-9]+$"))' "$work/download")
		for pkg in playwright-core playwright @playwright/test; do
			npm_package "$pkg" "$version" "/usr/share/nodejs/$pkg"
		done
		ln -sfn /usr/share/nodejs/@playwright/test/cli.js /usr/local/bin/playwright
		playwright --version >&2
		node -e 'require("@playwright/test"); require("playwright")'
		echo "playwright_version=$version"
		;;
esac
