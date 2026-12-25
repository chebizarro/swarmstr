#pragma once
#include <adwaita.h>
#include "../controller.h"

typedef enum {
    MANAGEMENT_JOBS, MANAGEMENT_HISTORY, MANAGEMENT_RUN, MANAGEMENT_ARTIFACTS,
    MANAGEMENT_ARTIFACT, MANAGEMENT_PREVIEW, MANAGEMENT_HEALTH, MANAGEMENT_STATUS,
    MANAGEMENT_USAGE, MANAGEMENT_DOCTOR, MANAGEMENT_N_OPERATIONS
} ManagementOperation;

const MetiqDesktopFeatureRule *management_feature(ManagementOperation);
const char *management_method(ManagementOperation);
GBytes *management_artifact_bytes(const json_t *payload, const char *id);
json_t *management_project(ManagementOperation, const json_t *, const char *id);
GtkWidget *management_page(const char *route);
void management_bind(GtkWidget *, AppController *, AppChange);
