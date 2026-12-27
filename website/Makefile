IMAGE := git.def.ms/dropz/web
TAG   := $(shell date +%Y%m%d)-$(shell git rev-parse --short HEAD)

.PHONY: release build run push deploy

release:
	./release.sh

build:
	podman build -t $(IMAGE):$(TAG) -t $(IMAGE):latest .

run: build
	podman run --rm -p 8080:8080 --read-only $(IMAGE):$(TAG)

push: build
	podman push $(IMAGE):$(TAG)
	podman push $(IMAGE):latest

# ArgoCD only rolls the pod when the manifest changes, and a merge there is a
# deploy, so the tag goes through a PR.
deploy: push
	@echo "open a PR on defms/k8s-gitops: applications/dropz-web/kustomization.yaml, newTag: $(TAG)"
