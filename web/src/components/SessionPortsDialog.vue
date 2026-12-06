<script setup lang="ts">
// Published ports are a property of the container, so changing them means the
// session gets a new one. That is why this dialog exists at all rather than a
// field on the session page: it is a rebuild, it takes a moment, and what it
// costs is worth saying before it happens.
import { computed, onMounted, onUnmounted, ref } from 'vue'
import Spinner from './Spinner.vue'
import Notice from './Notice.vue'
import ExposedPortsList from './ExposedPortsList.vue'
import { ApiError, api, type Session } from '../api'

const props = defineProps<{ session: Session }>()
const emit = defineEmits<{ close: []; updated: [session: Session] }>()

// Seeded from the session, so the dialog opens on what it already publishes and
// the usual edit is one number away.
const published = props.session.ports.map((p) => p.container)
const seed = published.join(', ')
const ports = ref(seed)
const address = ref(props.session.portAddress)
// What the server proposes in place of 0.0.0.0: the port host, when that is an
// address. See loadDefaults.
const proposedAddress = ref('0.0.0.0')
const error = ref<string | null>(null)
const saving = ref(false)
// The TCP ports the session's image declares with EXPOSE, offered as
// checkboxes above the field, and the ones of them that are ticked.
const imagePorts = ref<number[]>([])
const chosenImagePorts = ref<number[]>([])
// Why that list could not be read. A hint rather than a notice: the field
// still works, so it describes what the form lacks, not a request that failed.
const imagePortsError = ref<string | null>(null)

// The ports typed by hand. Anything that is not a number is dropped here and
// refused by the server if it somehow gets through: this is a convenience, not
// the check.
const typedPorts = computed(() =>
  ports.value
    .split(/[\s,]+/)
    .filter(Boolean)
    .map(Number)
    .filter((p) => Number.isInteger(p) && p > 0 && p < 65536),
)

// The ports as the API takes them: the ticked ones in the image's order, then
// the typed ones. A port both ticked and typed is sent once, because the server
// refuses a list that names one twice.
const publishedPorts = computed(() => [
  ...new Set([...imagePorts.value.filter((p) => chosenImagePorts.value.includes(p)), ...typedPorts.value]),
])

// Whether the chosen address reaches beyond this machine, which is what the
// warning is about. Anything that is not a loopback address does.
const exposed = computed(() => {
  const value = address.value.trim()
  return (
    publishedPorts.value.length > 0 &&
    value !== '' &&
    value !== '127.0.0.1' &&
    value !== 'localhost' &&
    value !== '::1'
  )
})

// Once the list is known, the published ports it offers move from the field to
// their checkboxes, so the dialog shows the session the way it would be chosen
// now. Only while the field still holds its seed: a port the user has deleted
// from it in the meantime must not come back ticked.
async function loadImagePorts() {
  try {
    const { ports: offered } = await api.sessions.exposedPorts(props.session.id)
    imagePorts.value = offered
    if (ports.value === seed) {
      chosenImagePorts.value = published.filter((p) => offered.includes(p))
      ports.value = published.filter((p) => !offered.includes(p)).join(', ')
    }
  } catch (e) {
    imagePortsError.value = message(e)
  }
}

// A session on every interface is offered the proposed address instead, the way
// a new session is, so the dialog suggests the binding the server is set up
// for. Only while the field still holds the seed: an address the user has typed
// in the meantime stays. Not fatal to fail — the field keeps what the session
// has, which is a binding that already works.
async function loadDefaults() {
  try {
    const { portAddress: proposed } = await api.sessions.defaults()
    proposedAddress.value = proposed
    if (props.session.portAddress === '0.0.0.0' && address.value === props.session.portAddress) {
      address.value = proposed
    }
  } catch {
    // See the comment above.
  }
}

async function save() {
  saving.value = true
  error.value = null
  try {
    emit('updated', await api.sessions.setPorts(props.session.id, {
      ports: publishedPorts.value,
      portAddress: address.value.trim(),
    }))
  } catch (e) {
    error.value = message(e)
  } finally {
    saving.value = false
  }
}

function message(e: unknown): string {
  if (e instanceof ApiError) return e.message
  return e instanceof Error ? e.message : String(e)
}

function onKeydown(event: KeyboardEvent) {
  if (event.key === 'Escape' && !saving.value) emit('close')
}

onMounted(() => {
  window.addEventListener('keydown', onKeydown)
  loadImagePorts()
  loadDefaults()
})
onUnmounted(() => window.removeEventListener('keydown', onKeydown))
</script>

<template>
  <div class="backdrop" @click.self="!saving && emit('close')">
    <section class="dialog">
      <header>
        <h2>Published ports</h2>
        <button type="button" class="icon" :disabled="saving" @click="emit('close')" aria-label="Close">
          ×
        </button>
      </header>

      <form @submit.prevent="save">
        <div v-if="imagePorts.length" class="field">
          <span>Ports the image exposes</span>
          <ExposedPortsList v-model="chosenImagePorts" :ports="imagePorts" :disabled="saving" />
        </div>

        <div class="row">
          <label class="field">
            <span>
              {{ imagePorts.length ? 'Other ports' : 'Container ports' }}
              <em>{{ imagePorts.length ? 'optional' : 'empty publishes nothing' }}</em>
            </span>
            <input v-model="ports" placeholder="3000, 5173" :disabled="saving" />
          </label>

          <label class="field">
            <span>On address</span>
            <input
              v-model="address"
              :placeholder="proposedAddress"
              :disabled="saving || !publishedPorts.length"
            />
          </label>
        </div>

        <p v-if="imagePortsError" class="hint">
          The ports this image exposes could not be read: {{ imagePortsError }}
        </p>

        <em class="note">
          Hexagon picks the host port and shows the pair once the session is up. Use
          <code>127.0.0.1</code> to keep these ports on the machine running Hexagon.
        </em>

        <p class="caution">
          Saving rebuilds this session's container from its image. The workspace and everything
          under the session's home directory are kept — they live on this machine — but anything
          installed inside the old container by hand is not.
        </p>

        <p v-if="exposed" class="warning">
          On <code>{{ address.trim() }}</code> these ports are open to anyone who can reach that
          address, with nothing in front of them — no password, and not Hexagon's own sign-in.
          Whatever the session runs on them is public to that network for as long as the session
          is up.
        </p>

        <Notice v-if="error" kind="error" :message="error" @dismiss="error = null" />

        <footer>
          <button type="button" :disabled="saving" @click="emit('close')">Cancel</button>
          <button type="submit" class="primary" :disabled="saving">
            <Spinner v-if="saving" />{{ saving ? 'Rebuilding…' : 'Save and rebuild' }}
          </button>
        </footer>
      </form>
    </section>
  </div>
</template>

<style scoped>
/* The backdrop and the panel itself come from style.css, shared with the other
   dialogs; only this one's width is its own. */
.dialog {
  width: min(34rem, 100%);
}

form {
  display: grid;
  gap: 0.9rem;
}

.row {
  display: flex;
  gap: 1rem;
}

.field {
  display: grid;
  gap: 0.35rem;
  flex: 1;
}

.field > span {
  display: flex;
  align-items: baseline;
  gap: 0.5rem;
  font-weight: 600;
  font-size: 0.9rem;
}

.field em,
.note {
  color: var(--text-muted);
  font-weight: 400;
  font-style: normal;
}

.note {
  font-size: 0.85rem;
}

.hint {
  margin: 0;
  color: var(--text-muted);
  font-size: 0.9rem;
}

input {
  padding: 0.5rem 0.6rem;
  border: 1px solid var(--border);
  border-radius: 6px;
  background: var(--bg);
  color: var(--text);
  font: inherit;
}

footer {
  display: flex;
  justify-content: flex-end;
  gap: 0.6rem;
}

button {
  padding: 0.5rem 0.9rem;
  border: 1px solid var(--border);
  border-radius: 6px;
  background: var(--bg);
  color: var(--text);
  font: inherit;
  cursor: pointer;
}

button:hover:not(:disabled) {
  border-color: var(--accent);
}

button:disabled {
  opacity: 0.5;
  cursor: default;
}

.primary {
  font-weight: 600;
}

/* What saving costs, said before it is spent: it is a consequence of the
   choice, not a failure, so it reads like the exposure warning below rather
   than like an error. */
.caution,
.warning {
  margin: 0;
  padding: 0.6rem 0.8rem;
  border: 1px solid var(--border);
  border-radius: 6px;
  color: var(--text-muted);
  font-size: 0.9rem;
}

.warning {
  border-color: var(--warning);
  color: var(--warning);
}

.error {
  margin: 0;
  padding: 0.6rem 0.8rem;
  border: 1px solid var(--error);
  border-radius: 6px;
  color: var(--error);
}
</style>
