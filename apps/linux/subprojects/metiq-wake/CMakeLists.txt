cmake_minimum_required(VERSION 3.20)
project(MetiqWakeSpotter LANGUAGES C)
include(FetchContent)
set(CMAKE_POSITION_INDEPENDENT_CODE ON)
set(BUILD_SHARED_LIBS OFF CACHE BOOL "" FORCE)
FetchContent_Declare(pocketsphinx
    URL https://files.pythonhosted.org/packages/ce/89/23e37c19bf30f0570088b7c4b548a666ca94331a6aa5a59b34402becc2d5/pocketsphinx-5.0.4.tar.gz
    URL_HASH SHA256=17d2971e998490def9554b6ba41886708422af5b4ae888723b1b077aab0fe8d4
    PATCH_COMMAND "${CMAKE_COMMAND}" -P "${CMAKE_CURRENT_SOURCE_DIR}/subproject-paths.cmake")
FetchContent_GetProperties(pocketsphinx)
if(NOT pocketsphinx_POPULATED)
    FetchContent_Populate(pocketsphinx)
    add_custom_target(check)

    add_subdirectory("${pocketsphinx_SOURCE_DIR}" "${pocketsphinx_BINARY_DIR}" EXCLUDE_FROM_ALL)
endif()
add_library(metiq-wake SHARED spotter.c)
target_link_libraries(metiq-wake PRIVATE pocketsphinx)
set_target_properties(metiq-wake PROPERTIES C_VISIBILITY_PRESET hidden)
if(WIN32)
    # Match the packaged DLL name for both MSVC and the MinGW/Clang ABI.
    set_target_properties(metiq-wake PROPERTIES PREFIX "")
endif()
install(TARGETS metiq-wake RUNTIME DESTINATION . LIBRARY DESTINATION .)
install(DIRECTORY "${pocketsphinx_SOURCE_DIR}/model/en-us/en-us/"
        DESTINATION acoustic PATTERN README EXCLUDE)
install(FILES pronunciation.dict LICENSE MODEL-LICENSE DESTINATION .)
enable_testing()
add_executable(wake-spotter-smoke smoke.c)
target_link_libraries(wake-spotter-smoke PRIVATE metiq-wake)
add_test(NAME WakeNativeModelSilence COMMAND wake-spotter-smoke
    "${pocketsphinx_SOURCE_DIR}/model/en-us/en-us"
    "${CMAKE_CURRENT_SOURCE_DIR}/pronunciation.dict")
