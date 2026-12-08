// The setup of the run whose setup files load the reset registry but never
// call installFileHooks(): the shared worker refuses each file it opens.
import '../resetRegistry';
