// swift-tools-version: 6.1
import PackageDescription

let package = Package(
    name: "MetiqKit",
    platforms: [.macOS(.v15)],
    products: [.library(name: "MetiqKit", targets: ["MetiqKit"]), .library(name: "MetiqNode", targets: ["MetiqNode"])],
    dependencies: [
        .package(path: "Packages/WakeSpotter"),
        .package(url: "https://github.com/sparkle-project/Sparkle", exact: "2.11.1"),
        .package(url: "https://github.com/migueldeicaza/SwiftTerm", exact: "1.21.0"),
        .package(url: "https://github.com/sqlcipher/GRDB.swift", exact: "7.12.1"),
        .package(url: "https://github.com/sqlcipher/SQLCipher.swift", exact: "4.14.0"),
        .package(url: "https://github.com/21-DOT-DEV/swift-secp256k1", exact: "0.21.1"),
        .package(url: "https://github.com/krzyzanowskim/CryptoSwift", exact: "1.8.4"),
    ],
    targets: [
        .target(name: "MetiqIdentity", dependencies: [
            .product(name: "libsecp256k1", package: "swift-secp256k1"),
            .product(name: "CryptoSwift", package: "CryptoSwift"),
        ]),
        .testTarget(name: "MetiqIdentityTests", dependencies: ["MetiqIdentity"]),
        .target(name: "MetiqKit", dependencies: ["MetiqIdentity"], exclude: ["RelayChat/README.md"]),
        .executableTarget(name: "MetiqApp", dependencies: [
            "MetiqKit", "MetiqIdentity", .product(name: "WakeSpotter", package: "WakeSpotter"), .product(name: "SwiftTerm", package: "SwiftTerm"),
            .product(name: "GRDB", package: "GRDB.swift"),
            .product(name: "SQLCipher", package: "SQLCipher.swift"),
            .product(name: "Sparkle", package: "Sparkle"),
        ]),
        .testTarget(name: "MetiqAppTests", dependencies: ["MetiqApp", "MetiqKit"]),
        .target(name: "MetiqNode", dependencies: ["MetiqKit"]),
        .testTarget(name: "MetiqNodeTests", dependencies: ["MetiqNode", "MetiqKit"]),
        .executableTarget(name: "MetiqConformance", dependencies: ["MetiqKit", "MetiqNode"]),
        .testTarget(name: "MetiqKitTests", dependencies: ["MetiqKit", "MetiqIdentity"]),
        .executableTarget(name: "MetiqRelayChatFixture", dependencies: ["MetiqKit", "MetiqIdentity"]),
    ]
)
