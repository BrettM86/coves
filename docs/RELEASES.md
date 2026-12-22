# Coves releases

Deploy a verified commit whenever it is ready. Cut a release when you have a
milestone worth recommending to self-hosters or a fix they should install.
There is no shared calendar or coordinated version bump.

The AppView, web client and Tidepool each own their annotated Git tags and
changelog. An example: a new moderation tool might take the AppView from
`v0.9.3` to `v0.10.0`. A web fix might take web from `v0.6.1` to `v0.6.2`.
Tidepool can stay where it is. Mobile keeps its store versions and Fastlane flow.

## Pick a milestone

- Before 1.0, increase the minor number for features or incompatible changes.
  Reset the patch number to zero. Flag any breaking change prominently.
- Increase the patch number for compatible fixes, including security updates.
- Choose 1.0 when the project commits to a supported interface and upgrade
  path. After that, use major versions for incompatible changes.

Clients should check capabilities and handle unsupported operations. A tag
doesn't tell you which lexicons a server implements or which features are on.
When a change spans repositories, document the rollout order and what older
clients will see. Roll out compatible readers before writers.

## Identify a build

Production builds record the Git revision in the Docker image label
`org.opencontainers.image.revision`. To map a running build to a milestone,
read the label and look up that commit in the corresponding full checkout:

```sh
revision=$(docker inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' coves-prod-appview)
git describe --match 'v[0-9]*.[0-9]*.[0-9]*' --always "$revision"
```

`v0.10.0-7-gabc1234` means seven commits beyond a milestone. Before the
first tag, Git prints a commit ID. Keep the image ID too when exact binary
identity matters: rebuilding the same commit can produce different bytes.

## Publish deliberately

Follow the repository's [release guide](../RELEASING.md). Review the notes
and verify the tagged commit before pushing that one tag. Never move a
published tag. Issue a new patch for corrections. A registry or
[release.software](https://release.software/) can mirror a milestone later;
neither is required to build, deploy or roll back.
