import type { CompanionContentPack } from './content';
import lumenManifest from './packs/lumen-v9/manifest.json';
import { images as lumenImages } from './packs/lumen-v9/catalog';
import emberManifest from './packs/ember-v9/manifest.json';
import { images as emberImages } from './packs/ember-v9/catalog';
import mossManifest from './packs/moss-v9/manifest.json';
import { images as mossImages } from './packs/moss-v9/catalog';
import boltManifest from './packs/bolt-v9/manifest.json';
import { images as boltImages } from './packs/bolt-v9/catalog';
import astraManifest from './packs/astra-v9/manifest.json';
import { images as astraImages } from './packs/astra-v9/catalog';
import tideManifest from './packs/tide-v9/manifest.json';
import { images as tideImages } from './packs/tide-v9/catalog';
import sageManifest from './packs/sage-v9/manifest.json';
import { images as sageImages } from './packs/sage-v9/catalog';

export const rosterPacks: Record<string, { pack: CompanionContentPack; images: Record<string, string> }> = {
  lumen: { pack: lumenManifest as unknown as CompanionContentPack, images: lumenImages },
  ember: { pack: emberManifest as unknown as CompanionContentPack, images: emberImages },
  moss: { pack: mossManifest as unknown as CompanionContentPack, images: mossImages },
  bolt: { pack: boltManifest as unknown as CompanionContentPack, images: boltImages },
  astra: { pack: astraManifest as unknown as CompanionContentPack, images: astraImages },
  tide: { pack: tideManifest as unknown as CompanionContentPack, images: tideImages },
  sage: { pack: sageManifest as unknown as CompanionContentPack, images: sageImages },
};
