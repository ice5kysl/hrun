class Hrun < Formula
  desc "Launch AI coding sessions across Local Mac and remote SSH hosts in 1 click"
  homepage "https://ice5kysl.github.io/hrun/"
  version "2.4.3"
  license "MIT"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-arm64.tar.gz"
      sha256 "9a5a6c4d4c711596790b69f8a18110d6a06f76f07113e414a8f9d23ce5a0516b"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-amd64.tar.gz"
      sha256 "edc5fb20cb2fd03c0a6fbd5060af7b2be5effee15f91018c5c9ad3cb78888796"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-arm64.tar.gz"
      sha256 "b9ef7f429e258e1ad86a016adafb3019e522f75034b59227dd99001a014577c6"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-amd64.tar.gz"
      sha256 "b84734500cbe68e8bc7e140a3f010cf6c6c35985775bd8518bbbf07131a6b73f"
    end
  end

  def install
    bin.install "hrun"
  end

  def caveats
    <<~EOS
      Quick start:
        hrun web        # Open the local Web workspace (127.0.0.1)
        hrun --help     # View CLI usage

      Optional Feishu mobile companion (hrun-bot):
        brew install ice5kysl/tap/hrun-bot
        Guide: https://ice5kysl.github.io/hrun/bot-guide.html
    EOS
  end

  test do
    assert_match "hrun v#{version}", shell_output("#{bin}/hrun --version")
  end
end
