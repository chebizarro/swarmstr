// swift-tools-version: 6.1
import PackageDescription

let package = Package(
    name: "WakeSpotter",
    platforms: [.macOS(.v15)],
    products: [.library(name: "WakeSpotter", targets: ["WakeSpotter"])],
    targets: [.target(name: "WakeSpotter")]
)
