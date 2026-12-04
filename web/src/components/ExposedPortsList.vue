<script setup lang="ts">
// The ports an image declares with EXPOSE, one checkbox each. Shared by the
// new-session dialog and the ports dialog, which both merge the ticked ports
// with the ones typed in their own free-text field.
defineProps<{ ports: number[]; disabled?: boolean }>()

// The ticked ports. Nothing is ticked on the user's behalf: the dialogs default
// the address to 0.0.0.0, so a pre-ticked port would be open to the network
// without anyone having chosen it.
const chosen = defineModel<number[]>({ required: true })
</script>

<template>
  <ul class="exposed">
    <li v-for="port in ports" :key="port">
      <label>
        <input type="checkbox" :value="port" v-model="chosen" :disabled="disabled" />
        <span>{{ port }}</span>
      </label>
    </li>
  </ul>
</template>

<style scoped>
/* The same box as the new-session dialog's repository list, so a long EXPOSE
   list scrolls inside the dialog instead of pushing its footer off the screen. */
.exposed {
  list-style: none;
  margin: 0;
  padding: 0;
  max-height: 10rem;
  overflow: auto;
  border: 1px solid var(--border);
  border-radius: 6px;
}

label {
  display: flex;
  align-items: center;
  gap: 0.5rem;
  padding: 0.4rem 0.7rem;
  border-bottom: 1px solid var(--border);
  font-variant-numeric: tabular-nums;
  cursor: pointer;
}

li:last-child label {
  border-bottom: none;
}

label:hover {
  background: var(--surface);
}
</style>
