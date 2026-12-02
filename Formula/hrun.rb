class Hrun < Formula
  desc "Launch AI coding sessions across Local Mac and remote SSH hosts in 1 click"
  homepage "https://ice5kysl.github.io/hrun/"
  version "2.4.2"
  license "MIT"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-arm64.tar.gz"
      sha256 "7bf58fec8b7e4589be2f4d920a9c49b8726d9e205db6a2505d40ec3bedc24de4"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-amd64.tar.gz"
      sha256 "5a6db7a1fc262a4661eae4ec4fa6758300d757b3b9abf1c4e4bc8c0b2d212917"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-arm64.tar.gz"
      sha256 "a96f03be981a8f97a6c2ef2802c9fa629741003de7e701a3a34a5bc310daa14d"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-amd64.tar.gz"
      sha256 "ae270eea3d81fb055ae0edb333b68384e788deadec8d51dc8da5e2d00bfab78e"
    end
  end

  def install
    bin.install "hrun"
  end

  test do
    assert_match "hrun v#{version}", shell_output("#{bin}/hrun --version")
  end
end
