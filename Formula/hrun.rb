class Hrun < Formula
  desc "Launch AI coding sessions across Local Mac and remote SSH hosts in 1 click"
  homepage "https://ice5kysl.github.io/hrun/"
  version "2.4.0"
  license "MIT"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-arm64.tar.gz"
      sha256 "9879123a02f17e65643471ab50f7fbb3cce8e09ec65234b17e4becc9c3315570"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-amd64.tar.gz"
      sha256 "ecd094bc2ed8626f9d0ea8badb6f3b10b05f4b7e90787db53b1320d97bde77c5"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-arm64.tar.gz"
      sha256 "2e72f4c40018cc4391513e127d2d75e0c24c1bbc9be2684d71055bd0b16637d4"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-amd64.tar.gz"
      sha256 "e3be19a6a2a8d6e57504b06832604cd8c57a2859c5cc5cd894f7dc9d48f62738"
    end
  end

  def install
    bin.install "hrun"
  end

  test do
    assert_match "hrun v#{version}", shell_output("#{bin}/hrun --version")
  end
end
