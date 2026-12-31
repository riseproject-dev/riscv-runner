# SPDX-License-Identifier: MIT

# Pinned versions and targets for the shared base (Dockerfile.ubuntu) and the
# workload images built on it (ci/, mcp/). Values are rewritten by
# scripts/update-versions.py; hashes must be updated by hand.

variable "REGISTRY" {
  default = "ghcr.io/riseproject-dev/riscv-runner"
}

variable "TAG" {
  default = "local"
}

variable "COMMON_ARGS" {
  default = {
    GO122_VERSION = "1.22.12"
    GO122_SHA256  = "f03a084aabc812fdc15b29acd5e1ee18e13b3c80be22aec43990119afcaf4947" # https://go.dev/dl/go1.22.12.linux-riscv64.tar.gz
    GO123_VERSION = "1.23.12"
    GO123_SHA256  = "5798eda8c167dd620feb54e1bcca1b4cc014a529821d8c01f31d7e17a43cb8ed" # https://go.dev/dl/go1.23.12.linux-riscv64.tar.gz
    GO124_VERSION = "1.24.13"
    GO124_SHA256  = "9a8166261489d3f38c7a568785b7012c123e3561779d282d568a72d58506754f" # https://go.dev/dl/go1.24.13.linux-riscv64.tar.gz
    GO125_VERSION = "1.25.14"
    GO125_SHA256  = "c47a1bd1ca1fef087920c9a5d648af77a90071f5af305b6e4c426a3dea982983" # https://dl.google.com/go/go1.25.14.linux-riscv64.tar.gz.sha256
    GO126_VERSION = "1.26.1"
    GO126_SHA256  = "56f8a63ae986c75e91001d65e17648564a10f0d2b18d696d13c91e459da1abd4" # https://go.dev/dl/go1.26.1.linux-riscv64.tar.gz

    NODE20_VERSION = "20.20.2"
    NODE20_SHA256  = "97a1b381eb457a904973cd3fa7999feb4fded5d286f4da08bbd0bf112601b0f4" # https://unofficial-builds.nodejs.org/download/release/v20.20.2/SHASUMS256.txt
    NODE22_VERSION = "22.23.5"
    NODE22_SHA256  = "a177812a2eafbcff5ee0795a4e2befdb0dbdd06ddc8f8f106c8cd7e91cc5ee3b" # https://unofficial-builds.nodejs.org/download/release/v22.23.5/SHASUMS256.txt
    NODE24_VERSION = "24.22.3"
    NODE24_SHA256  = "1171bf8e0522e896ddddb7bc5e616eb24a6d81e682a2c7d5dd0d4150f23f34ca" # https://unofficial-builds.nodejs.org/download/release/v24.22.3/SHASUMS256.txt

    GRADLE_VERSION = "9.9.3"
    GRADLE_SHA256  = "4f2135b741f272acc88c168a52202a0a63fceee0cd61ee753da79694cd2b1e4b" # https://services.gradle.org/distributions/gradle-9.9.3-bin.zip.sha256
    MAVEN_VERSION  = "3.10.2"
    MAVEN_SHA256   = "8ba13121794243e604dbca50439f6ae649ce602675a167129556fd502947b249"

    RUSTUP_VERSION        = "1.29.3"
    RUSTTOOLCHAIN_VERSION = "1.100.1"

    MOBY_VERSION          = "28.0.4"
    TINI_VERSION          = "0.19.1"
    DOCKERCOMPOSE_VERSION = "2.38.2"
    DOCKERCOMPOSE_SHA256  = "67c65c4015db38b526b262cee9d98915f8fcb56b42be7926a21a7ec2ec0c3d2c"
    DOCKERBUILDX_VERSION  = "0.39.1"
    DOCKERBUILDX_SHA256   = "b0af9b8cf5e8e244ea4049b4ca897c77a0b8b0d78c1b1cd7b8324d451de71ed8" # https://github.com/docker/buildx/releases/v0.39.1
    KUBECTL_VERSION       = "1.37.3"
    NINJA_VERSION         = "1.13.2"
    PIPX_VERSION          = "1.16.7"
    PIPX_CHECKSUM         = "sha256:302633d0061e0ab4269257501cbe1338cde5f00f22f121543706624aada0145e" # https://github.com/pypa/pipx/releases/1.16.7

    # https://github.com/riseproject-dev/github-actions-runner/releases (tag is v<VERSION>-riscv64-<BUILD>)
    RUNNER_VERSION  = "2.339.1"
    RUNNER_BUILD    = "20261220192445"
    RUNNER_CHECKSUM = "sha256:cf8a6341d9de7dd71476b2c6b610f8b1c1678d4344ceb49bc87042a8f2f3e4ef"
  }
}

# Python tarballs are built per Ubuntu release, see
# https://github.com/riseproject-dev/python-versions/releases (tag is
# <VERSION>-<BUILD>).
variable "OS_ARGS" {
  default = {
    "24.04" = {
      PYTHON311_VERSION  = "3.11.18"
      PYTHON311_BUILD    = "50417535761"
      PYTHON311_SHA256   = "73cd33174fae5cba8322a25dfbaa446116cb4bcfca3b408096316819cccf3a0c"
      PYTHON312_VERSION  = "3.12.16"
      PYTHON312_BUILD    = "50417557429"
      PYTHON312_SHA256   = "76b23a4deb07814e14cbdf9cfa25fe86e4743c3ffe102f3c9847ac8273b62701"
      PYTHON313_VERSION  = "3.13.18"
      PYTHON313_BUILD    = "50417578441"
      PYTHON313_SHA256   = "5ed674ea404eeeba32d842f67f229c402b7d956b5abb7e666d9d8424a8f1ce6b"
      PYTHON313T_SHA256  = "dc10924047e4f6a0cb8596cafbe2bed1f0da01b0e214e25f70f25c8cf844a9a6"
      PYTHON314_VERSION  = "3.14.10"
      PYTHON314_BUILD    = "50417598719"
      PYTHON314_SHA256   = "dd8f1d143fe24920ec94af5578f368728b229c2546c69737e5cf370f5906e855"
      PYTHON314T_SHA256  = "dede1bc680d194fd74e65484cda8fcf256bfb422224c78951ae61e6a4d079d9d"
      PYTHON315_VERSION  = "3.15.2"
      PYTHON315_BUILD    = "50417619243"
      PYTHON315_SHA256   = "718ac769c41c7e1e0b5440082b3fd433cf10a2980178d7347cf821db124d1d53"
      PYTHON315T_SHA256  = "66070a4a1f095b8e6b3cd50e231c1ca0d9de3e2116a1859658aed1b83ae52a0e"
    }
    "26.04" = {
      PYTHON311_VERSION  = "3.11.18"
      PYTHON311_BUILD    = "50417535761"
      PYTHON311_SHA256   = "72d630031f81f24a2920d706c518be47558b76ac12198043f830aec35a3007f1"
      PYTHON312_VERSION  = "3.12.16"
      PYTHON312_BUILD    = "50417557429"
      PYTHON312_SHA256   = "b1c83690345dbb9c48c2baca55a98e6cb5ca05504bb3c511ed2eaa376e99185e"
      PYTHON313_VERSION  = "3.13.18"
      PYTHON313_BUILD    = "50417578441"
      PYTHON313_SHA256   = "0b436cb1d302e11be6e6d71e41acf3f5a7a8adbc709983f77619e71a4d24c12d"
      PYTHON313T_SHA256  = "97d2ff4dfcc70cec05349aeb8d0e2512047d4d94b30c056bfa79242acdca839d"
      PYTHON314_VERSION  = "3.14.11"
      PYTHON314_BUILD    = "50430441025"
      PYTHON314_SHA256   = "058f56fef14aabf85751be64b2cd87173df9ff8b0f3bccfe83f0b5a60399a638"
      PYTHON314T_SHA256  = "c03bd4aa1a3cea88ac7cf231a733af97baef703b5438c01c54c2afc3a3abf6b4"
      PYTHON315_VERSION  = "3.15.3"
      PYTHON315_BUILD    = "50417698299"
      PYTHON315_SHA256   = "48e56c09ba8d0757d7ea842c6e60e9837646072cb91974e2a66c36767c59d683"
      PYTHON315T_SHA256  = "6ea04fceecc0e23879b1e08dfc5eca91d7e11cb8121f5983ebe2d808538797bc"
    }
  }
}

# Filled in by docker/metadata-action on CI; empty for local builds.
target "docker-metadata-action" {}

# Restricts every target to one Ubuntu release, e.g. OS_VERSION=24.04.
variable "OS_VERSION" {
  default = ""
}

group "default" {
  targets = ["ci-ubuntu", "mcp-ubuntu"]
}

# Shared base for every workload. Never pushed: the workload targets below
# consume it through a `target:` context, so building them in one bake
# invocation gives their images identical base layers.
target "ubuntu-base" {
  name       = "ubuntu-base-${replace(os, ".", "-")}"
  matrix     = { os = OS_VERSION == "" ? keys(OS_ARGS) : [OS_VERSION] }
  context    = "."
  dockerfile = "Dockerfile.ubuntu"
  platforms  = ["linux/riscv64"]
  args       = merge(COMMON_ARGS, OS_ARGS[os], { OS_VERSION = os })
}

target "ci-ubuntu" {
  name       = "ci-ubuntu-${replace(os, ".", "-")}"
  matrix     = { os = OS_VERSION == "" ? keys(OS_ARGS) : [OS_VERSION] }
  inherits   = ["docker-metadata-action"]
  context    = "ci"
  contexts   = { base = "target:ubuntu-base-${replace(os, ".", "-")}" }
  dockerfile = "Dockerfile.ubuntu"
  platforms  = ["linux/riscv64"]
  args       = merge(COMMON_ARGS, OS_ARGS[os], { OS_VERSION = os, IMAGE_VERSION = TAG })
  tags       = ["${REGISTRY}/ci/ubuntu-${os}:${TAG}"]
}

target "mcp-ubuntu" {
  name       = "mcp-ubuntu-${replace(os, ".", "-")}"
  matrix     = { os = OS_VERSION == "" ? keys(OS_ARGS) : [OS_VERSION] }
  inherits   = ["docker-metadata-action"]
  context    = "mcp"
  contexts   = { base = "target:ubuntu-base-${replace(os, ".", "-")}" }
  dockerfile = "Dockerfile.ubuntu"
  platforms  = ["linux/riscv64"]
  args       = merge(COMMON_ARGS, OS_ARGS[os], { OS_VERSION = os })
  tags       = ["${REGISTRY}/mcp/ubuntu-${os}:${TAG}"]
}
