#!/usr/bin/env bash
# Packages the chart with the given versions and default image, for publishing as an OCI artifact.
# Works on a copy: Chart.yaml and values.yaml in git stay as they are, deployments following git
# tags set the image themselves. Used by build.yaml.
set -euo pipefail

if [ $# -ne 4 ]; then
  echo "usage: $0 <chart version> <app version> <image> <output directory>" >&2
  exit 2
fi
version=$1 app_version=$2 image=$3 out=$4

chart=$(cd "$(dirname "$0")/.." && pwd)/helm-chart/ingress-allowlisting-controller
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# -L: crds/ holds symlinks to config/crd/bases, which would dangle in the copy.
cp -RL "$chart" "$work/chart"

values=$work/chart/values.yaml
sed "s|^\(  fullyQualifiedURL:\) .*|\1 ${image}|" "$values" >"$work/values.yaml"
if ! grep -qxF "  fullyQualifiedURL: ${image}" "$work/values.yaml"; then
  echo "image.fullyQualifiedURL not found in ${chart}/values.yaml" >&2
  exit 1
fi
cp "$work/values.yaml" "$values"

helm package "$work/chart" --version "$version" --app-version "$app_version" --destination "$out"
