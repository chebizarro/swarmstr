#pragma once
#include <adwaita.h>
#include "../controller.h"

GtkWidget *tasks_page_new(void);
void tasks_page_bind(GtkWidget *, AppController *, AppChange);
void task_visual_order_reconcile(GPtrArray *, const json_t *tasks);
void task_visual_order_move(GPtrArray *, const char *id, int delta);
