# Contributing to RunnerHub

The [public repository](https://github.com/eutelic/runnerhub-public) contains a source snapshot for each release. Development and the project's own CI run separately. A change to the public copy of a file can be overwritten by the next export.

## Report a problem

Search the [public issues](https://github.com/eutelic/runnerhub-public/issues) first. For a new issue, include the release tag, operating system, CPU architecture, installation method, steps to reproduce, expected result and actual result. For a scheduling problem, include the requested label and what the dashboard reported about the pool and host.

Use an example repository name. Omit tokens, keys, setup links, private addresses, database files and unredacted logs. [Report security issues privately](SECURITY.md#reporting-a-vulnerability).

## Suggest a change

Describe the problem and a small example in an issue. For a patch, include the source tag you started from, the behavior you changed and how you tested it. Keep unrelated formatting changes separate.

The main Go module and the nested scale-set module declare their own Go versions in [go.mod](../go.mod) and [scaleset/go.mod](../scaleset/go.mod). From the project root, run the checks for the code you touched.

```sh
go test ./...
go vet ./...
(cd scaleset && go test ./... && go vet ./...)
```

For a local installation from source, see the [quickstart](QUICKSTART.md). Use a disposable instance and a trusted private test repository for a live job. The [development guide](DEV_INSTANCE.md) also lists offline checks that don't need a GitHub App.

For the public page and its graphics, see the [media kit](MEDIA.md). Check narrow screens and reduced motion as well as the full-size animations.
