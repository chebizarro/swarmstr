# PocketSphinx 5.0.4 assumes it is built at the CMake root.
file(READ "src/CMakeLists.txt" source)
string(REPLACE "CMAKE_SOURCE_DIR" "PROJECT_SOURCE_DIR" source "${source}")
string(REPLACE "CMAKE_BINARY_DIR" "PROJECT_BINARY_DIR" source "${source}")
file(WRITE "src/CMakeLists.txt" "${source}")
