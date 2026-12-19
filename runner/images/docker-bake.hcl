# SPDX-License-Identifier: MIT

# Pinned versions for Dockerfile.ubuntu. Values are rewritten by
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
    RUNNER_BUILD    = "20261218202416"
    RUNNER_CHECKSUM = "sha256:0b3b66c08d81dd15ef670822bc8fd77cf3aa704c061534b6ef525da1257002f0"
  }
}

# Python tarballs are built per Ubuntu release, see
# https://github.com/riseproject-dev/python-versions/releases (tag is
# <VERSION>-<BUILD>). An empty SHA256 means no build exists yet for that
# release: the Dockerfile installs a stub.
variable "OS_ARGS" {
  default = {
    "24.04" = {
      PYTHON310_VERSION  = "3.10.22"
      PYTHON310_BUILD    = "36862634982"
      PYTHON310_SHA256   = "aa94f84817ff3dcb839aaa1460606f42c749f1415a8b928211ad01099be995d3"
      PYTHON311_VERSION  = "3.11.18"
      PYTHON311_BUILD    = "40463735725"
      PYTHON311_SHA256   = "c62d02f6f5afaec6511cd837644a2dac93ba49f5a7fa31a525c08fa5652e0cc1"
      PYTHON312_VERSION  = "3.12.16"
      PYTHON312_BUILD    = "40498088023"
      PYTHON312_SHA256   = "bbd7c7dc51f963e9507a645482b44a047d7e569c02b788d3361e5a2abfcc8180"
      PYTHON313_VERSION  = "3.13.18"
      PYTHON313_BUILD    = "40498088070"
      PYTHON313_SHA256   = "dbf7963bb1a51920c4e893a3e6ded060b21e518d33523ffdea3bea8b1cc2169b"
      PYTHON313T_SHA256  = "f0bea0322e9a63203c1837db41498288dc6d80906a55cb0bb2316460c5219bc6"
      PYTHON314_VERSION  = "3.14.10"
      PYTHON314_BUILD    = "47093013573"
      PYTHON314_SHA256   = "d6d71346763bf87f478404ea0b669fe5578d6351f2bbe9766f70e3538c1125f0"
      PYTHON314T_SHA256  = "a0e001a99fe400555a8350901c56344e704c18a0477714ddae46bfc64e5e2940"
      PYTHON315_VERSION  = "3.15.2"
      PYTHON315_BUILD    = "47092920806"
      PYTHON315_SHA256   = "e4d39c631f4b071e09e364fa04b5b0114bb56d0d9440ffefb1354d3a346c7b28"
      PYTHON315T_SHA256  = "a310fd5de14610f81100530e213632a7bc3d47ef481831c6178b51746e0f19f5"
    }
    "26.04" = {
      PYTHON310_VERSION  = "3.10.22"
      PYTHON310_BUILD    = ""
      PYTHON310_SHA256   = ""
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
      PYTHON314_VERSION  = "3.14.10"
      PYTHON314_BUILD    = "50417598719"
      PYTHON314_SHA256   = "f2b05c3295ebf1bdbecf4139f48d2a2f2ae1df29f2b099af045007d7b0021dca"
      PYTHON314T_SHA256  = "cf9fab52d281589c7728c3c7a0e2deb49b721a46f7ab13e22274b288f5240d40"
      PYTHON315_VERSION  = "3.15.2"
      PYTHON315_BUILD    = "50417619243"
      PYTHON315_SHA256   = "2934e6af1fb3b58f36f1a29d5681520f363b723e82816c0d023c896d5603158b"
      PYTHON315T_SHA256  = "0e879ed153d2460fd6ee1322dfee5ee8e75973f5cb6fa41fa759d0b35a4d171f"
    }
  }
}

# Filled in by docker/metadata-action on CI; empty for local builds.
target "docker-metadata-action" {}

group "default" {
  targets = ["ubuntu"]
}

target "ubuntu" {
  name       = "ubuntu-${replace(os, ".", "-")}"
  matrix     = { os = keys(OS_ARGS) }
  inherits   = ["docker-metadata-action"]
  context    = "."
  dockerfile = "Dockerfile.ubuntu"
  platforms  = ["linux/riscv64"]
  args       = merge(COMMON_ARGS, OS_ARGS[os], { OS_VERSION = os })
  tags       = ["${REGISTRY}/runner/ubuntu-${os}:${TAG}"]
}
