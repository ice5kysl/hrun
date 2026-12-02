class Hrun < Formula
  desc "Launch AI coding sessions across Local Mac and remote SSH hosts in 1 click"
  homepage "https://ice5kysl.github.io/hrun/"
  version "2.4.1"
  license "MIT"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-arm64.tar.gz"
      sha256 "c79e60d4848ca56a7eca985a40ab0b495fe19576c88f31b61b7f1f040a1ab99c"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-amd64.tar.gz"
      sha256 "3bba544a2c6bd64bf33e8af38c669c2a380fbbd92bcb043b0bea4ae7662b3256"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-arm64.tar.gz"
      sha256 "cf51d2b77575a45d74b8f353f6354f2249782af1f327ae2cf3a3a13619c892eb"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-amd64.tar.gz"
      sha256 "1c31190c3163ad59719776b3fbc8e435ad163c68b95ade7b12720926f640f37e"
    end
  end

  def install
    bin.install "hrun"
  end

  test do
    assert_match "hrun v#{version}", shell_output("#{bin}/hrun --version")
  end
end
