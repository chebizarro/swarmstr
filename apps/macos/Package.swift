// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "MetiqKit",
    platforms: [.macOS(.v15)],
    products: [.library(name: "MetiqKit", targets: ["MetiqKit"]), .library(name: "MetiqNode", targets: ["MetiqNode"])],
    targets: [
        .target(name: "MetiqKit"),
        .target(name: "MetiqNode", dependencies: ["MetiqKit"]),
        .executableTarget(name: "MetiqConformance", dependencies: ["MetiqKit", "MetiqNode"]),
        .testTarget(name: "MetiqKitTests", dependencies: ["MetiqKit"]),
    ]
)
