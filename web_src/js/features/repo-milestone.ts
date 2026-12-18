import {registerGlobalEventFunc} from '../modules/observer.ts';

export function initRepoMilestone() {
  registerGlobalEventFunc('click', 'onMilestoneClearDeadlineClick', (btn: HTMLElement) => {
    btn.closest('form')!.querySelector<HTMLInputElement>('input[name=deadline]')!.value = '';
  });
}
