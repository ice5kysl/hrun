class Hrun < Formula
  desc "Launch AI coding sessions across Local Mac and remote SSH hosts in 1 click"
  homepage "https://ice5kysl.github.io/hrun/"
  version "2.3.0"
  license "MIT"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-arm64.tar.gz"
      sha256 "REPLACE_WITH_DARWIN_ARM64_SHA256"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-amd64.tar.gz"
      sha256 "REPLACE_WITH_DARWIN_AMD64_SHA256"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-arm64.tar.gz"
      sha256 "REPLACE_WITH_LINUX_ARM64_SHA256"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-amd64.tar.gz"
      sha256 "REPLACE_WITH_LINUX_AMD64_SHA256"
    end
  end

  def install
    bin.install "hrun"
  end

  test do
    assert_match "hrun v#{version}", shell_output("#{bin}/hrun --version")
  end
end
