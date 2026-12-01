# cnpg-e2e

A three-node k3s cluster with CloudNativePG, installed airgapped by the same commands in production and in its e2e, which breaks it in scenarios.

`versions/versions.yaml` names every source: each image as `registry`, `repository`, `tag` and `digest`, each chart as `registry`, `repository` and `tag`, and each download as `url` and `sha256`. No code names a registry. The cluster's images and charts come from Docker Hardened Images on `dhi.io`, and the barman-cloud chart from `ghcr.io/cloudnative-pg/charts`.

## Logins

Only `go run ./cmd/fill fetch` and `go run ./cmd/update` read from the registries of the versions file. They use the logins of `docker login`, so log in to each registry that asks for one first:

```bash
docker login dhi.io            # Docker Hub user with DHI access
# or, for registries elsewhere:
aws ecr get-login-password | docker login --username AWS --password-stdin <account>.dkr.ecr.<region>.amazonaws.com
az acr login --name <registry>
```

## Production

On a machine with Go and internet, from the checkout:

```bash
docker login dhi.io
go run ./cmd/fill fetch -o fill.tar         # every file, chart and image in one archive
```

Carry `fill.tar` into the airgap if needed. Then, on a machine with the checkout and SSH to the nodes:

```bash
go run ./cmd/fill push fill.tar <registry host:port>   # files/, and every image into the nodes' registry
cd ansible && ansible-playbook -i <inventory> install.yml
```

The registry is the writable Distribution on the S3 bucket that the registry of every node reads. Every node sends every pull to its own registry (`ansible/k3s/registries.yaml`) and never to the image's own host. The inventory sets `selinux=true` or `false` for the group `nodes`, and the environment holds the charts' secrets (`ansible/roles/helmfile`). The same steps upgrade a running cluster.

## e2e

On an amd64 machine with Go and Docker:

```bash
docker login dhi.io
go run ./cmd/fill fetch -o fill.tar
go run ./e2e list
go run ./e2e -fill fill.tar <scenario>
```

A scenario reads the versions file from the archive and pulls nothing from the cluster's sources. What only the lab runs, under `lab`, is not in the archive: Docker pulls the lab's images, and the e2e downloads kubectl and kubectl-cnpg. The upgrade scenarios also need the archive of main's versions file, with the run's `k3s.previous`:

```bash
git show origin/main:versions/versions.yaml >main.yaml
go run ./e2e -fill fill.tar baseline main.yaml >baseline.yaml
go run ./cmd/fill fetch -versions baseline.yaml -o baseline.tar
go run ./e2e -fill fill.tar -baseline baseline.tar upgrade
```

A scenario on a running cluster starts from the cache under `lab.cache` when git and the cache have one, or installs fresh. `go run ./e2e -fill fill.tar -push install` saves the cache; it needs git and a login that may push there.

## Other registries

Copy each image and chart to your registry with its digest, for example with `regctl image copy`, then change `registry` and `repository` in a copy of the versions file and fetch from it. A chart keeps its name, the last part of its repository, since its wrapper's values are under that name.

```bash
docker login registry.example.com
go run ./cmd/fill fetch -versions my-versions.yaml -o fill.tar
```

`lab.cache` names where the cache is kept: the e2e pushes `<registry>/<repository>/cache-<container>:<commit>` for the containers `s3`, `acme`, `k3s-1`, `k3s-2` and `k3s-3`. A registry that does not make repositories on push, such as ECR without a [creation template](https://docs.aws.amazon.com/AmazonECR/latest/userguide/repository-creation-templates.html), needs those five first. Leave `lab.cache` out to run without a cache. The k3s airgap images in `k3s.images` are the contents of the k3s tarball, not sources.

## Nightly

A nightly moves every image and chart to its newest tag of the same kind (`go run ./cmd/update -latest`), runs every scenario on that versions file, and releases it with `report.yaml`. `go run ./cmd/update` without `-latest` writes the current digests of the same tags. The nightly does not change `main`: when a pinned digest stops pulling from its registry, run `go run ./cmd/update` and commit the new pins by pull request.

Licence: Apache License 2.0.
