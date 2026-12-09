#include <stdbool.h>
#include <stdint.h>

unsigned long aoUndoProbeLevels(void *window);
void aoUndoProbeSetLevels(void *window, unsigned long levels);
bool aoUndoProbeShellSharesUndo(void *window);
bool aoUndoProbeHostedSharesUndo(void *window);
int aoUndoProbeDrain(void *window);
void aoUndoProbeTypeEdits(void *window, int count, uintptr_t handle);
char *aoUndoProbeProgress(void);
