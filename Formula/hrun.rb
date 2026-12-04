class Hrun < Formula
  desc "Launch AI coding sessions across Local Mac and remote SSH hosts in 1 click"
  homepage "https://ice5kysl.github.io/hrun/"
  version "2.4.5"
  license "MIT"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-arm64.tar.gz"
      sha256 "99e95ed352d34ffab06878e1178034a55cd26b74e014bbd274e881ef89482486"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-darwin-amd64.tar.gz"
      sha256 "e376c6a2087660c69e170faf0b649c7dbf982c31e9cd5c99bb289cd5f60ae1bb"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-arm64.tar.gz"
      sha256 "041c341ba33a6c6667c2477bc9098c3bf1592a5054115a52cda0d4bc56d3e0cd"
    else
      url "https://github.com/ice5kysl/hrun/releases/download/v#{version}/hrun-linux-amd64.tar.gz"
      sha256 "81a9ace120a37f9e58ddd0ad9c1fb63893e5b314fb74a77a3d3e946534390553"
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
