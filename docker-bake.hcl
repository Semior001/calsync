# The calsync image. Tags come from TAGS (set by the images workflow from the
# git ref, or by the Taskfile), so no version is written here.

variable "REGISTRY" {
  default = "ghcr.io/semior001"
}

# defaults match the Dockerfile's ARGs and the binary's own default
variable "VERSION" {
  default = "unknown"
}

variable "REVISION" {
  default = "unknown"
}

variable "BUILD_DATE" {
  default = "unknown"
}

# comma-separated, e.g. "sha-abc1234,main"
variable "TAGS" {
  default = "local"
}

group "default" {
  targets = ["calsync"]
}

target "calsync" {
  context    = "."
  dockerfile = "Dockerfile"
  platforms  = ["linux/amd64"]
  tags       = [for t in split(",", TAGS) : "${REGISTRY}/calsync:${trimspace(t)}"]
  args = {
    VERSION    = VERSION
    BUILD_DATE = BUILD_DATE
  }
  labels = {
    "org.opencontainers.image.source"      = "https://github.com/Semior001/calsync"
    "org.opencontainers.image.revision"    = REVISION
    "org.opencontainers.image.version"     = VERSION
    "org.opencontainers.image.created"     = BUILD_DATE
    "org.opencontainers.image.description" = "calsync: copies ICS feeds into Google calendars"
  }
  # The cleanup workflow deletes untagged package versions. Provenance and
  # SBOM are pushed as untagged manifests inside an image index, so deleting
  # them would break the tagged images: keep both off and every pushed image
  # a single linux/amd64 manifest.
  attest = [
    "type=provenance,disabled=true",
    "type=sbom,disabled=true",
  ]
}
